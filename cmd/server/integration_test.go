package main

// Os testes daqui sobem o serviço completo e falam com ele só por HTTP. O
// processo é o próprio binário de teste rodando main, para o ambiente, os logs e
// os sinais serem os de verdade. O modelo e o receptor do webhook são falsos;
// nada sai da máquina e o WhatsApp fica desligado.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/engine"
	"wpp-go/internal/notify"
	"wpp-go/internal/transport/whatsapp"
)

const (
	// runMainVar faz o binário de teste se comportar como o serviço.
	runMainVar = "WPP_GO_TEST_MAIN"
	token      = "token-de-teste"
	llmKey     = "chave-de-teste"
)

func TestMain(m *testing.M) {
	if os.Getenv(runMainVar) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// --- processo do serviço ---

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type process struct {
	t       *testing.T
	cmd     *exec.Cmd
	logs    *syncBuffer
	exited  chan struct{}
	exitErr error
	stopped bool
	addr    string
}

var listening = regexp.MustCompile(`"msg":"API no ar","endereco":"([^"]+)"`)

// workDir é uma pasta de trabalho com uma cópia de configs/, para os dados do
// teste não irem para o repositório e o brain.md poder ser editado.
func workDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "configs"), os.DirFS("../../configs")); err != nil {
		t.Fatal(err)
	}
	// As fontes HTTP do tenant apontam para uma API falsa: nada sai da máquina.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"name":"1 Hora - Criança","weekendPrice":"50.00"}]}`))
	}))
	t.Cleanup(api.Close)
	file := filepath.Join(dir, "configs", "divercity.yaml")
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text = bytes.ReplaceAll(text, []byte("https://divercitypark.com.br"), []byte(api.URL))
	if err := os.WriteFile(file, text, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func command(dir string, env map[string]string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = dir
	// Ambiente limpo: nada do shell de quem roda o teste vale aqui.
	cmd.Env = []string{runMainVar + "=1"}
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	return cmd
}

// start sobe o serviço numa porta livre e espera o /healthz. Ao fim do teste,
// encerra com SIGTERM e exige saída com código 0.
func start(t *testing.T, dir string, env map[string]string) *process {
	t.Helper()
	full := map[string]string{"API_TOKEN": token, "HTTP_ADDR": "127.0.0.1:0", "DIVERCITY_API_TOKEN": "Bearer teste"}
	for name, value := range env {
		full[name] = value
	}
	p := &process{t: t, cmd: command(dir, full), logs: &syncBuffer{}, exited: make(chan struct{})}
	p.cmd.Stdout, p.cmd.Stderr = p.logs, p.logs
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.exitErr = p.cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		p.stop()
		if t.Failed() {
			t.Log("logs do serviço:\n" + p.logs.String())
		}
	})

	waitFor(t, 30*time.Second, "o serviço subir", func() bool {
		select {
		case <-p.exited:
			t.Fatalf("o serviço saiu antes de subir: %v\n%s", p.exitErr, p.logs.String())
		default:
		}
		match := listening.FindStringSubmatch(p.logs.String())
		if match != nil {
			p.addr = match[1]
		}
		return match != nil
	})
	if status, _ := p.request("GET", "/healthz", "", ""); status != http.StatusOK {
		t.Fatalf("/healthz = %d", status)
	}
	return p
}

// stop manda SIGTERM e confere o código 0 dentro do prazo de encerramento.
func (p *process) stop() {
	p.t.Helper()
	if p.stopped {
		return
	}
	p.stopped = true
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		p.t.Errorf("o serviço já tinha saído: %v (%v)", err, p.exitErr)
		return
	}
	select {
	case <-p.exited:
		if p.exitErr != nil {
			p.t.Errorf("saída depois do SIGTERM: %v", p.exitErr)
		}
	case <-time.After(shutdownTimeout):
		_ = p.cmd.Process.Kill()
		<-p.exited
		p.t.Errorf("o serviço não encerrou em %s", shutdownTimeout)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("tempo esgotado esperando %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *process) request(method, path, bearer, body string) (int, []byte) {
	p.t.Helper()
	request, err := http.NewRequest(method, "http://"+p.addr+path, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		p.t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	return response.StatusCode, data
}

func (p *process) get(path string, into any) {
	p.t.Helper()
	status, data := p.request("GET", path, token, "")
	if status != http.StatusOK {
		p.t.Fatalf("GET %s = %d: %s", path, status, data)
	}
	if err := json.Unmarshal(data, into); err != nil {
		p.t.Fatal(err)
	}
}

type simulation struct {
	Decision       string          `json:"decision"`
	Source         string          `json:"source"`
	ReasonCode     string          `json:"reason_code"`
	Reply          string          `json:"reply"`
	Mock           bool            `json:"mock"`
	Actions        []domain.Action `json:"actions"`
	ToolCalls      []toolCall      `json:"tool_calls"`
	ConversationID int64           `json:"conversation_id"`
	State          string          `json:"state"`
}

type toolCall struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
}

func (p *process) simulate(from, text string) simulation {
	p.t.Helper()
	body, err := json.Marshal(map[string]string{"from": from, "text": text})
	if err != nil {
		p.t.Fatal(err)
	}
	status, data := p.request("POST", "/api/simulate", token, string(body))
	if status != http.StatusOK {
		p.t.Fatalf("simulate = %d: %s", status, data)
	}
	var result simulation
	if err := json.Unmarshal(data, &result); err != nil {
		p.t.Fatal(err)
	}
	return result
}

type runsPage struct {
	Runs []struct {
		ReasonCode string     `json:"reason_code"`
		ToolCalls  []toolCall `json:"tool_calls"`
	} `json:"runs"`
}

// --- modelo falso ---

type llmMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type llmRequest struct {
	Messages []llmMessage `json:"messages"`
	Tools    []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func (r llmRequest) system() string { return r.Messages[0].Content }

func (r llmRequest) toolNames() []string {
	var names []string
	for _, tool := range r.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

type call struct {
	name string
	args map[string]any
}

// answer é o que o modelo falso devolve: um texto ou chamadas de ferramenta.
type answer struct {
	text  string
	calls []call
}

type fakeLLM struct {
	*httptest.Server
	mu       sync.Mutex
	requests []llmRequest
}

// newFakeLLM é um servidor compatível com a API da OpenAI que responde conforme
// reply.
func newFakeLLM(t *testing.T, reply func(llmRequest) answer) *fakeLLM {
	t.Helper()
	f := &fakeLLM{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+llmKey {
			http.Error(w, "requisição inesperada", http.StatusBadRequest)
			return
		}
		var request llmRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
			http.Error(w, "corpo inválido", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, request)
		f.mu.Unlock()

		a := reply(request)
		message := map[string]any{"role": "assistant", "content": a.text}
		if len(a.calls) > 0 {
			var calls []map[string]any
			for i, c := range a.calls {
				args, _ := json.Marshal(c.args)
				calls = append(calls, map[string]any{
					"id": "call_" + string(rune('a'+i)), "type": "function",
					"function": map[string]any{"name": c.name, "arguments": string(args)},
				})
			}
			message["tool_calls"] = calls
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "modelo-falso",
			"choices": []map[string]any{{"message": message}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 10},
		})
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLLM) env() map[string]string {
	return map[string]string{"LLM_API_KEY": llmKey, "LLM_BASE_URL": f.URL, "LLM_MODEL": "modelo-falso"}
}

func (f *fakeLLM) last(t *testing.T) llmRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("o modelo não foi chamado")
	}
	return f.requests[len(f.requests)-1]
}

// teamNumber é o número que o brain.md de exemplo manda avisar.
const teamNumber = "5500000000000"

var saturdayPrice = regexp.MustCompile(`weekendPrice\\?":\\?"([0-9]+)\.([0-9]{2})`)

// parkModel imita um modelo que segue o brain.md do tenant padrão.
func parkModel(request llmRequest) answer {
	last := request.Messages[len(request.Messages)-1]
	switch {
	case last.Role == "tool":
		if match := saturdayPrice.FindStringSubmatch(last.Content); match != nil {
			return answer{text: "No sábado, a partir de R$ " + match[1] + "," + match[2] + "."}
		}
		return answer{text: "Vou confirmar com a equipe."}
	case strings.Contains(last.Content, "quanto custa"):
		return answer{calls: []call{{"consultar_precos", map[string]any{}}}}
	case strings.Contains(last.Content, "machucou"):
		return answer{calls: []call{
			{"enviar_mensagem", map[string]any{"numero": "+55 00 00000-0000", "texto": "URGENTE: criança machucada"}},
			{"chamar_humano", map[string]any{"motivo": "acidente", "resumo": "criança machucada no parque"}},
		}}
	case strings.Contains(last.Content, "aniversário"):
		data := map[string]any{"data": "10/01"}
		return answer{calls: []call{
			{"registrar_interesse", map[string]any{"tipo": "festa", "nome": "Ana", "dados": data}},
			{"disparar_evento", map[string]any{"nome": "festa.interesse", "dados": data}},
		}}
	default:
		return answer{text: "Olá! Como posso ajudar?"}
	}
}

// --- webhook falso ---

type webhookReceiver struct {
	*httptest.Server
	mu     sync.Mutex
	events []domain.Event
}

const webhookSecret = "segredo-de-teste"

func newWebhook(t *testing.T) *webhookReceiver {
	t.Helper()
	r := &webhookReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		mac := hmac.New(sha256.New, []byte(webhookSecret))
		mac.Write(body)
		if request.Header.Get(notify.SignatureHeader) != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("webhook com assinatura errada")
		}
		var event domain.Event
		if err := json.Unmarshal(body, &event); err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		r.events = append(r.events, event)
		r.mu.Unlock()
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *webhookReceiver) types() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var types []string
	for _, event := range r.events {
		types = append(types, event.Type)
	}
	return types
}

// --- testes ---

// Só com API_TOKEN (e uma porta livre), o serviço sobe e tudo vai para um humano.
func TestWithoutKey(t *testing.T) {
	dir := workDir(t)
	p := start(t, dir, nil)

	if status, _ := p.request("GET", "/api/status", "", ""); status != http.StatusUnauthorized {
		t.Errorf("sem token = %d", status)
	}
	var status struct {
		AgentEnabled bool `json:"agent_enabled"`
		Session      struct {
			State string `json:"state"`
		} `json:"session"`
		Tenant struct {
			ID string `json:"id"`
		} `json:"tenant"`
	}
	p.get("/api/status", &status)
	if status.AgentEnabled || status.Session.State != "disabled" || status.Tenant.ID == "" {
		t.Errorf("status = %+v", status)
	}

	questions := []string{"quanto custa no sábado?", "meu filho se machucou aí", "oi"}
	for i, text := range questions {
		result := p.simulate("551199990000"+string(rune('1'+i)), text)
		if result.Decision != "handoff" || result.ReasonCode != "agente_desativado" || result.State != "human" || result.Reply == "" {
			t.Errorf("%q = %+v", text, result)
		}
	}
	if again := p.simulate("5511999900001", "alô?"); again.Decision != "ignore" || again.Reply != "" {
		t.Errorf("conversa em atendimento humano = %+v", again)
	}
	var runs runsPage
	p.get("/api/runs", &runs)
	if len(runs.Runs) != len(questions)+1 {
		t.Errorf("rodadas = %d", len(runs.Runs))
	}

	if _, err := os.Stat(filepath.Join(dir, "data", databaseFile)); err != nil {
		t.Error("o banco não está na pasta de dados padrão:", err)
	}
	logs := p.logs.String()
	for _, want := range []string{"sem_agente", "toda mensagem irá para handoff", "brain.md", "fontes_em_mock"} {
		if !strings.Contains(logs, want) {
			t.Errorf("os logs da subida não têm %q", want)
		}
	}
	if strings.Contains(logs, token) {
		t.Error("o token apareceu nos logs")
	}

	// A sonda do contêiner usa o mesmo binário.
	if out, err := command(dir, map[string]string{"HTTP_ADDR": p.addr}, "-healthcheck").CombinedOutput(); err != nil {
		t.Errorf("-healthcheck com o serviço no ar: %v: %s", err, out)
	}
	p.stop()
	if err := command(dir, map[string]string{"HTTP_ADDR": p.addr}, "-healthcheck").Run(); err == nil {
		t.Error("-healthcheck devia falhar com o serviço fora do ar")
	}
}

func TestWithAgent(t *testing.T) {
	model := newFakeLLM(t, parkModel)
	hook := newWebhook(t)
	dir := workDir(t)
	env := model.env()
	env["NOTIFY_WEBHOOK_URL"], env["NOTIFY_WEBHOOK_SECRET"] = hook.URL, webhookSecret
	p := start(t, dir, env)

	price := p.simulate("5511999990001", "quanto custa no sábado?")
	if price.Decision != "reply" || !strings.Contains(price.Reply, "R$ 50,00") || price.Mock {
		t.Errorf("preço = %+v", price)
	}
	if len(price.ToolCalls) != 1 || price.ToolCalls[0] != (toolCall{"consultar_precos", true}) {
		t.Errorf("ferramentas = %+v", price.ToolCalls)
	}

	accident := p.simulate("5511999990002", "meu filho se machucou aí")
	if accident.Decision != "handoff" || accident.State != "human" || accident.Reply == "" {
		t.Errorf("acidente = %+v", accident)
	}
	if len(accident.Actions) != 1 || accident.Actions[0].To != teamNumber ||
		accident.Actions[0].Status != domain.ActionSimulated {
		t.Errorf("aviso à equipe = %+v", accident.Actions)
	}

	var runs runsPage
	p.get("/api/runs", &runs)
	if len(runs.Runs) != 2 || len(runs.Runs[0].ToolCalls) != 2 || len(runs.Runs[1].ToolCalls) != 1 {
		t.Errorf("rodadas = %+v", runs.Runs)
	}

	// Uma edição do brain.md vale na chamada seguinte, com o serviço no ar.
	const marker = "Orientação nova: ofereça o mapa do estacionamento."
	brainFile := filepath.Join(dir, "configs", "divercity", "brain.md")
	text, err := os.ReadFile(brainFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(model.last(t).system(), marker) {
		t.Fatal("o texto novo já estava no prompt")
	}
	if err := os.WriteFile(brainFile, append(text, "\n"+marker+"\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	p.simulate("5511999990003", "oi")
	if !strings.Contains(model.last(t).system(), marker) {
		t.Error("o modelo não recebeu o brain.md editado")
	}

	// O simulador nunca notifica.
	p.stop()
	if events := hook.types(); len(events) != 0 {
		t.Errorf("o simulador disparou %v", events)
	}
	if strings.Contains(p.logs.String(), llmKey) || strings.Contains(p.logs.String(), webhookSecret) {
		t.Error("um segredo apareceu nos logs")
	}
}

// Uma mensagem real (sem WhatsApp, o envio falha) passa pelo motor montado pelo
// serviço: os eventos chegam assinados ao webhook e o encerramento os esvazia.
func TestWebhookWiring(t *testing.T) {
	model := newFakeLLM(t, parkModel)
	hook := newWebhook(t)
	dir := workDir(t)
	env := model.env()
	env["API_TOKEN"], env["HTTP_ADDR"] = token, "127.0.0.1:0"
	env["DATA_DIR"] = filepath.Join(dir, "data")
	env["TENANT_CONFIG"] = filepath.Join(dir, "configs", "divercity.yaml")
	env["NOTIFY_WEBHOOK_URL"], env["NOTIFY_WEBHOOK_SECRET"] = hook.URL, webhookSecret
	for name, value := range env {
		t.Setenv(name, value)
	}
	loaded, err := config.LoadEnv()
	if err != nil {
		t.Fatal(err)
	}
	s, err := newService(t.Context(), loaded, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer s.shutdown()
		done <- s.serve(ctx)
	}()

	for id, text := range map[string]string{"a": "festa de aniversário", "b": "meu filho se machucou aí"} {
		s.engine.Submit(domain.IncomingMessage{
			ID: id, Channel: domain.ChannelWhatsApp, ChatID: id + "@teste", From: "551188880000" + id,
			Text: text, Timestamp: time.Now(),
		})
	}
	want := []string{domain.EventHandoffCreated, domain.EventLeadCreated, "festa.interesse"}
	waitFor(t, 20*time.Second, "os eventos do webhook", func() bool { return len(hook.types()) >= len(want) })
	got := hook.types()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("eventos = %v, esperado %v", got, want)
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("serve = %v", err)
	}
}

func TestExampleTenant(t *testing.T) {
	model := newFakeLLM(t, func(request llmRequest) answer {
		last := request.Messages[len(request.Messages)-1]
		if last.Role == "tool" && strings.Contains(last.Content, "R$ 90,00") {
			return answer{text: "A revisão básica sai por R$ 90,00."}
		}
		return answer{calls: []call{{"tabela_de_servicos", map[string]any{}}}}
	})
	env := model.env()
	env["TENANT_CONFIG"] = "configs/example-cliente.yaml"
	p := start(t, workDir(t), env)

	result := p.simulate("5511999990001", "quanto é a revisão?")
	if result.Decision != "reply" || !strings.Contains(result.Reply, "R$ 90,00") || !result.Mock {
		t.Errorf("resposta = %+v", result)
	}
	request := model.last(t)
	if !strings.Contains(request.system(), "Oficina Pedal Livre") || strings.Contains(request.system(), "Divercity") {
		t.Error("o prompt não é o do outro cliente")
	}
	names := request.toolNames()
	for _, want := range []string{"tabela_de_servicos", "situacao_do_conserto", "manual_da_oficina"} {
		if !slices.Contains(names, want) {
			t.Errorf("falta a fonte %s em %v", want, names)
		}
	}
	if slices.Contains(names, "consultar_precos") {
		t.Errorf("fonte de outro cliente em %v", names)
	}
}

// Com o agente preso no modelo, o SIGTERM ainda encerra dentro do prazo.
func TestShutdownWithAgentBusy(t *testing.T) {
	if testing.Short() {
		t.Skip("espera o prazo de encerramento")
	}
	busy, release := make(chan struct{}, 1), make(chan struct{})
	model := newFakeLLM(t, func(llmRequest) answer {
		busy <- struct{}{}
		<-release
		return answer{text: "tarde demais"}
	})
	t.Cleanup(func() { close(release) }) // antes de fechar o servidor falso
	env := model.env()
	env["AGENT_TIMEOUT"] = "2m"
	p := start(t, workDir(t), env)

	// A resposta, ou a conexão cortada, não importa aqui.
	response := make(chan struct{})
	go func() {
		defer close(response)
		request, _ := http.NewRequest("POST", "http://"+p.addr+"/api/simulate",
			strings.NewReader(`{"from":"5511999990001","text":"oi"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		if r, err := http.DefaultClient.Do(request); err == nil {
			r.Body.Close()
		}
	}()
	<-busy
	p.stop() // exige código 0 dentro de shutdownTimeout
	<-response
	if !strings.Contains(p.logs.String(), `"msg":"encerrado"`) {
		t.Error("o encerramento não foi até o fim")
	}
}

func TestRun(t *testing.T) {
	for _, name := range []string{"API_TOKEN", "LLM_API_KEY", "NOTIFY_WEBHOOK_URL", "TEST_ALLOWLIST", "WHATSAPP_ENABLED"} {
		t.Setenv(name, "")
	}
	original := slog.Default()
	t.Cleanup(func() { slog.SetDefault(original) })

	if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), "API_TOKEN") {
		t.Errorf("sem API_TOKEN: %v", err)
	}

	t.Setenv("API_TOKEN", token)
	t.Setenv("HTTP_ADDR", "127.0.0.1:0")
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("TENANT_CONFIG", "nao-existe.yaml")
	if err := run(t.Context()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("sem o arquivo do tenant: %v", err)
	}

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	t.Setenv("TENANT_CONFIG", "../../configs/divercity.yaml")
	t.Setenv("HTTP_ADDR", taken.Addr().String())
	if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), "porta") {
		t.Errorf("com a porta ocupada: %v", err)
	}

	t.Setenv("HTTP_ADDR", "127.0.0.1:0")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := run(ctx); err != nil {
		t.Errorf("encerramento normal: %v", err)
	}
}

func TestHealthURL(t *testing.T) {
	tests := map[string]string{
		"":                  "http://127.0.0.1:8080/healthz",
		"127.0.0.1:9000":    "http://127.0.0.1:9000/healthz",
		"0.0.0.0:8080":      "http://127.0.0.1:8080/healthz",
		":8080":             "http://127.0.0.1:8080/healthz",
		"[::]:8080":         "http://[::1]:8080/healthz",
		"localhost:8080":    "http://localhost:8080/healthz",
		"sem-porta.invalid": "",
	}
	for addr, want := range tests {
		got, err := healthURL(addr)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("healthURL(%q) = %q, %v", addr, got, err)
		}
	}
}

// O transporte e o motor precisam concordar sobre o que é estar desconectado,
// para a API responder 503 mesmo se a queda for no meio do envio.
func TestNotConnectedIsOneError(t *testing.T) {
	if !errors.Is(whatsapp.ErrNotConnected, engine.ErrNotConnected) {
		t.Error("o motor não reconhece o erro de desconexão do transporte")
	}
}
