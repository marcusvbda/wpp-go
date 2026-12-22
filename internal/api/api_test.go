package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/engine"
	"wpp-go/internal/store"
)

const (
	token    = "segredo-de-teste"
	tenantID = "loja"
	person   = "5511999990001"
	ownPhone = "5511777770000"
)

var ctx = context.Background()

// decider grava a mensagem, como o cérebro, e decide pelo texto.
type decider struct{ store *store.Store }

func (d decider) Handle(ctx context.Context, msg domain.IncomingMessage) (domain.Decision, error) {
	conversation, _, err := d.store.SaveIncoming(ctx, msg)
	if err != nil {
		return domain.Decision{}, err
	}
	decision := domain.Decision{
		Kind: domain.DecisionReply, Source: domain.SourceAgent,
		ReasonCode: domain.ReasonAgentReply, Reason: "respondeu",
		Reply: "custa 10", ConversationID: conversation.ID,
	}
	switch msg.Text {
	case "ações":
		decision.Mock = true
		decision.ToolCalls = []domain.ToolCall{{Name: "precos", Args: "{}", Text: "10", OK: true, Mock: true}}
		decision.Actions = []domain.Action{
			{Type: domain.ActionSendMessage, To: "5511888880000", Text: "aviso", Status: domain.ActionPending},
			{Type: domain.ActionEvent, Name: "orcamento", Status: domain.ActionPending},
			{Type: domain.ActionLead, Name: "festa", Text: "Ana", Status: domain.ActionPending},
		}
	case "socorro":
		decision.Kind, decision.Source = domain.DecisionHandoff, domain.SourceSystem
		decision.ReasonCode, decision.Reply = domain.ReasonAgentDisabled, "vou chamar uma pessoa"
	}
	return decision, nil
}

type sender struct {
	mu   sync.Mutex
	sent []string
	err  error
}

func (s *sender) SendText(_ context.Context, _, text string, _ domain.SendOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	s.sent = append(s.sent, text)
	return "out-" + strconv.Itoa(len(s.sent)), nil
}

func (s *sender) MarkRead(context.Context, string, []string) error { return nil }

func (s *sender) ResolvePhone(_ context.Context, phone string) (string, error) { return phone, nil }

type session struct{ status domain.SessionStatus }

func (s *session) Status() domain.SessionStatus { return s.status }

type fixture struct {
	t       *testing.T
	store   *store.Store
	engine  *engine.Engine
	sender  *sender
	session *session
	logs    *bytes.Buffer
	options Options
	handler http.Handler
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	f := &fixture{t: t, store: db, sender: &sender{}, logs: &bytes.Buffer{}}
	f.session = &session{domain.SessionStatus{
		State: domain.SessionConnected, Phone: ownPhone,
		Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}}
	tenant := &config.Tenant{
		ID: tenantID, Name: "Loja", MaxReplyChars: 500,
		Messages: config.Messages{Handoff: "vou chamar uma pessoa"},
		Pace:     config.Pace{MaxPerMinute: 100},
		Sources:  []config.Source{{Name: "precos", Type: config.SourceMock}},
	}
	logger := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.engine, err = engine.New(engine.Options{
		Tenant: tenant, Store: db, Decider: decider{db}, Sender: f.sender, Session: f.session,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.engine.Shutdown(ctx) })

	f.options = Options{
		Token: token, Tenant: tenant, Store: db, Engine: f.engine, Session: f.session,
		AgentEnabled: true, Allowlist: []string{person, "5511888880000"}, Logger: logger,
	}
	f.build()
	return f
}

func (f *fixture) build() {
	f.t.Helper()
	server, err := New(f.options)
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = server.Handler()
}

// do faz uma requisição autenticada; com corpo, ele é JSON.
func (f *fixture) do(method, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return f.serve(r)
}

func (f *fixture) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// ok exige 200 e devolve o JSON decodificado em T.
func ok[T any](f *fixture, method, target, body string) T {
	f.t.Helper()
	w := f.do(method, target, body)
	var out T
	if w.Code != http.StatusOK {
		f.t.Fatalf("%s %s: status %d: %s", method, target, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatalf("%s %s: %v: %s", method, target, err, w.Body)
	}
	return out
}

// wantError confere o status e o formato do erro.
func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("erro fora do formato: %v: %s", err, w.Body)
	}
	if w.Code != status || body.Error.Code != code || body.Error.Message == "" {
		t.Errorf("status %d, corpo %s; queria %d %q", w.Code, w.Body, status, code)
	}
	if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("Content-Type %q", got)
	}
}

// conversation cria uma conversa real do WhatsApp com uma mensagem não lida.
func (f *fixture) conversation(phone string) int64 {
	f.t.Helper()
	c, _, err := f.store.SaveIncoming(ctx, domain.IncomingMessage{
		TenantID: tenantID, ID: "in-" + phone, Channel: domain.ChannelWhatsApp,
		ChatID: phone, From: phone, Name: "Ana", Text: "oi",
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return c.ID
}

func path(id int64, suffix string) string {
	return "/api/conversations/" + strconv.FormatInt(id, 10) + suffix
}

func TestAuthentication(t *testing.T) {
	f := newFixture(t)
	id := f.conversation(person)
	routes := []struct{ method, target string }{
		{"GET", "/api/status"},
		{"GET", "/api/conversations"},
		{"GET", path(id, "")},
		{"POST", path(id, "/pause")},
		{"POST", path(id, "/resume")},
		{"POST", path(id, "/takeover")},
		{"POST", path(id, "/reply")},
		{"GET", "/api/runs"},
		{"POST", "/api/simulate"},
		{"GET", "/api"},
		{"GET", "/api/"},
		{"GET", "/api/nao-existe"},
		{"DELETE", "/api/status"},
		{"GET", "/outra"},
		{"GET", "/healthz/x"},
	}
	headers := []string{"", "Bearer errado", "Bearer ", "Bearer " + token + "x", "Basic " + token, token}
	for _, route := range routes {
		for _, header := range headers {
			r := httptest.NewRequest(route.method, route.target, strings.NewReader(`{"text":"oi"}`))
			r.Header.Set("Content-Type", "application/json")
			if header != "" {
				r.Header.Set("Authorization", header)
			}
			w := f.serve(r)
			if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%s %s com %q: status %d", route.method, route.target, header, w.Code)
				continue
			}
			wantError(t, w, http.StatusUnauthorized, "unauthorized")
		}
	}
	// Sem token nada muda.
	c, err := f.store.GetConversation(ctx, tenantID, id)
	if err != nil || c.State != domain.StateBot || len(f.sender.sent) != 0 {
		t.Errorf("estado %q, enviadas %v, erro %v", c.State, f.sender.sent, err)
	}

	r := httptest.NewRequest("GET", "/api/status", nil)
	r.Header.Set("Authorization", "bearer "+token)
	if w := f.serve(r); w.Code != http.StatusOK {
		t.Errorf("o esquema não diferencia maiúsculas: status %d", w.Code)
	}
}

func TestHealth(t *testing.T) {
	f := newFixture(t)
	for _, state := range []domain.SessionState{domain.SessionConnected, domain.SessionDisconnected} {
		f.session.status.State = state
		w := f.serve(httptest.NewRequest("GET", "/healthz", nil))
		want := `{"status":"ok","whatsapp":{"state":"` + string(state) + `","connected":` +
			strconv.FormatBool(state == domain.SessionConnected) + "}}\n"
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("status %d, corpo %s; queria %s", w.Code, w.Body, want)
		}
	}

	f.options.Session = nil
	f.build()
	w := f.serve(httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"disabled"`) {
		t.Errorf("sem sessão: %d %s", w.Code, w.Body)
	}
}

func TestStatus(t *testing.T) {
	f := newFixture(t)
	got := f.do("GET", "/api/status", "").Body.String()
	want := `{"session":{"state":"connected","connected":true,"phone":"` + ownPhone +
		`","since":"2026-01-02T03:04:05Z"},"tenant":{"id":"loja","name":"Loja"},` +
		`"agent_enabled":true,"allowlist":{"active":true,"count":2},"has_mock_sources":true}` + "\n"
	if got != want {
		t.Errorf("corpo %s; queria %s", got, want)
	}

	f.options.Session, f.options.Allowlist, f.options.AgentEnabled = nil, nil, false
	f.build()
	got = f.do("GET", "/api/status", "").Body.String()
	for _, part := range []string{`"state":"disabled","connected":false,"phone":"","since":null`,
		`"agent_enabled":false`, `"allowlist":{"active":false,"count":0}`} {
		if !strings.Contains(got, part) {
			t.Errorf("falta %s em %s", part, got)
		}
	}
}

func TestConversations(t *testing.T) {
	f := newFixture(t)
	if got := f.do("GET", "/api/conversations", "").Body.String(); got != `{"conversations":[],"next_cursor":""}`+"\n" {
		t.Errorf("lista vazia: %s", got)
	}
	first, second := f.conversation(person), f.conversation("5511999990002")

	page := ok[conversationsBody](f, "GET", "/api/conversations?limit=1", "")
	if len(page.Conversations) != 1 || page.NextCursor == "" {
		t.Fatalf("primeira página: %+v", page)
	}
	c := page.Conversations[0]
	if c.ID != second || c.Unread != 1 || c.State != domain.StateBot || c.Channel != domain.ChannelWhatsApp ||
		c.LastMessage == nil || c.LastMessage.Text != "oi" {
		t.Errorf("conversa: %+v", c)
	}
	page = ok[conversationsBody](f, "GET", "/api/conversations?limit=1&cursor="+page.NextCursor, "")
	if len(page.Conversations) != 1 || page.Conversations[0].ID != first || page.NextCursor != "" {
		t.Errorf("segunda página: %+v", page)
	}

	wantError(t, f.do("GET", "/api/conversations?limit=0", ""), http.StatusBadRequest, "invalid_limit")
	wantError(t, f.do("GET", "/api/conversations?limit=x", ""), http.StatusBadRequest, "invalid_limit")
	wantError(t, f.do("GET", "/api/conversations?cursor=%21", ""), http.StatusBadRequest, "invalid_cursor")

	detail := f.do("GET", path(first, ""), "").Body.String()
	for _, part := range []string{`"conversation":{"id":`, `"messages":[{`, `"runs":[]`, `"handoffs":[]`} {
		if !strings.Contains(detail, part) {
			t.Errorf("falta %s em %s", part, detail)
		}
	}
}

func TestUnknownConversation(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"999", "0", "-1", "abc"} {
		base := "/api/conversations/" + id
		wantError(t, f.do("GET", base, ""), http.StatusNotFound, "not_found")
		for _, action := range []string{"/pause", "/resume", "/takeover"} {
			wantError(t, f.do("POST", base+action, ""), http.StatusNotFound, "not_found")
		}
		wantError(t, f.do("POST", base+"/reply", `{"text":"oi"}`), http.StatusNotFound, "not_found")
	}
	wantError(t, f.do("GET", "/api/nao-existe", ""), http.StatusNotFound, "not_found")
	wantError(t, f.do("DELETE", "/api/status", ""), http.StatusNotFound, "not_found")
}

func TestStateChanges(t *testing.T) {
	f := newFixture(t)
	id := f.conversation(person)
	for _, step := range []struct {
		action string
		state  domain.ConversationState
	}{
		{"/pause", domain.StatePaused},
		{"/resume", domain.StateBot},
		{"/takeover", domain.StateHuman},
		{"/takeover", domain.StateHuman},
	} {
		c := ok[domain.Conversation](f, "POST", path(id, step.action), "")
		if c.ID != id || c.State != step.state {
			t.Errorf("%s: conversa %+v", step.action, c)
		}
	}
}

func TestReply(t *testing.T) {
	f := newFixture(t)
	id := f.conversation(person)

	c := ok[domain.Conversation](f, "POST", path(id, "/reply"), `{"text":"olá"}`)
	if c.State != domain.StateHuman || c.Unread != 0 || c.LastMessage == nil ||
		c.LastMessage.Text != "olá" || c.LastMessage.Author != domain.AuthorHuman {
		t.Errorf("conversa: %+v", c)
	}
	if len(f.sender.sent) != 1 || f.sender.sent[0] != "olá" {
		t.Errorf("enviadas: %v", f.sender.sent)
	}

	f.sender.err = errors.New("detalhe interno do envio")
	w := f.do("POST", path(id, "/reply"), `{"text":"de novo"}`)
	wantError(t, w, http.StatusServiceUnavailable, "send_failed")
	if strings.Contains(w.Body.String(), "detalhe interno") {
		t.Errorf("vazou o erro: %s", w.Body)
	}
}

func TestReplyDisconnected(t *testing.T) {
	f := newFixture(t)
	id := f.conversation(person)
	f.session.status.State = domain.SessionDisconnected

	wantError(t, f.do("POST", path(id, "/reply"), `{"text":"olá"}`),
		http.StatusServiceUnavailable, "whatsapp_unavailable")
	c, err := f.store.GetConversation(ctx, tenantID, id)
	if err != nil || c.State != domain.StateBot || len(f.sender.sent) != 0 {
		t.Errorf("nada devia mudar: %+v, %v", c, err)
	}
}

func TestInvalidBodies(t *testing.T) {
	f := newFixture(t)
	id := f.conversation(person)
	long := strings.Repeat("a", maxTextChars+1)
	huge := strings.Repeat("a", maxBodyBytes)

	for _, target := range []string{path(id, "/reply"), "/api/simulate"} {
		valid := `{"text":"oi"}`
		if target == "/api/simulate" {
			valid = `{"from":"` + person + `","text":"oi"}`
		}
		for _, body := range []string{"", "{", "[]", `"oi"`, valid + "{}", valid + "x",
			`{"text":1}`, strings.Replace(valid, "}", `,"extra":1}`, 1)} {
			r := httptest.NewRequest("POST", target, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", "application/json; charset=utf-8")
			wantError(t, f.serve(r), http.StatusBadRequest, "invalid_body")
		}
		for _, body := range []string{strings.Replace(valid, "oi", huge, 1), valid + strings.Repeat(" ", maxBodyBytes)} {
			wantError(t, f.do("POST", target, body), http.StatusRequestEntityTooLarge, "body_too_large")
		}
		wantError(t, f.do("POST", target, strings.Replace(valid, "oi", long, 1)),
			http.StatusBadRequest, "text_too_long")
		wantError(t, f.do("POST", target, strings.Replace(valid, "oi", "  ", 1)),
			http.StatusBadRequest, "invalid_text")

		for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
			r := httptest.NewRequest("POST", target, strings.NewReader(valid))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", contentType)
			wantError(t, f.serve(r), http.StatusUnsupportedMediaType, "unsupported_media_type")
		}
	}

	for _, from := range []string{"", "123", "abc5511999990001", "1234567890123456", person + "@s.whatsapp.net"} {
		wantError(t, f.do("POST", "/api/simulate", `{"from":"`+from+`","text":"oi"}`),
			http.StatusBadRequest, "invalid_phone")
	}
	if len(f.sender.sent) != 0 {
		t.Errorf("enviadas: %v", f.sender.sent)
	}
}

func TestSimulate(t *testing.T) {
	f := newFixture(t)
	// O simulador não depende do WhatsApp.
	f.session.status.State = domain.SessionDisconnected

	plain := f.do("POST", "/api/simulate", `{"from":"+55 (11) 99999-0001","text":"quanto custa?"}`).Body.String()
	for _, part := range []string{`"decision":"reply"`, `"source":"agent"`, `"reason_code":"resposta_do_agente"`,
		`"reply":"custa 10"`, `"actions":[]`, `"tool_calls":[]`, `"mock":false`, `"state":"bot"`} {
		if !strings.Contains(plain, part) {
			t.Errorf("falta %s em %s", part, plain)
		}
	}

	got := ok[simulateBody](f, "POST", "/api/simulate", `{"from":"`+person+`","text":"ações"}`)
	if !got.Mock || len(got.ToolCalls) != 1 || len(got.Actions) != 3 || got.ConversationID == 0 {
		t.Fatalf("simulação: %+v", got)
	}
	for _, action := range got.Actions {
		if action.Status != domain.ActionSimulated {
			t.Errorf("ação %+v", action)
		}
	}

	handoff := ok[simulateBody](f, "POST", "/api/simulate", `{"from":"`+person+`","text":"socorro"}`)
	if handoff.Decision != domain.DecisionHandoff || handoff.State != domain.StateHuman || handoff.Reply == "" {
		t.Errorf("handoff: %+v", handoff)
	}
	if len(f.sender.sent) != 0 {
		t.Errorf("o simulador enviou: %v", f.sender.sent)
	}

	wantError(t, f.do("POST", path(handoff.ConversationID, "/reply"), `{"text":"oi"}`),
		http.StatusConflict, "simulator_conversation")

	detail := f.do("GET", path(handoff.ConversationID, ""), "").Body.String()
	for _, part := range []string{`"channel":"simulator"`, `"runs":[{`, `"handoffs":[{`} {
		if !strings.Contains(detail, part) {
			t.Errorf("falta %s em %s", part, detail)
		}
	}

	if err := f.engine.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	wantError(t, f.do("POST", "/api/simulate", `{"from":"`+person+`","text":"oi"}`),
		http.StatusServiceUnavailable, "shutting_down")
}

func TestRuns(t *testing.T) {
	f := newFixture(t)
	if got := f.do("GET", "/api/runs", "").Body.String(); got != `{"runs":[],"next_cursor":""}`+"\n" {
		t.Errorf("lista vazia: %s", got)
	}
	f.do("POST", "/api/simulate", `{"from":"`+person+`","text":"ações"}`)
	f.do("POST", "/api/simulate", `{"from":"5511999990002","text":"socorro"}`)

	page := ok[runsBody](f, "GET", "/api/runs?limit=1", "")
	if len(page.Runs) != 1 || page.Runs[0].Source != domain.SourceSystem || page.NextCursor == "" {
		t.Fatalf("primeira página: %+v", page)
	}
	page = ok[runsBody](f, "GET", "/api/runs?limit=1&cursor="+page.NextCursor, "")
	if len(page.Runs) != 1 || page.Runs[0].Source != domain.SourceAgent || page.NextCursor != "" {
		t.Errorf("segunda página: %+v", page)
	}

	got := f.do("GET", "/api/runs?source=agent", "").Body.String()
	for _, part := range []string{`"source":"agent"`, `"kind":"reply"`, `"tool_calls":[{"name":"precos"`,
		`"status":"simulated"`, `"latency_ns":`, `"input_tokens":0`, `"cost_usd":null`} {
		if !strings.Contains(got, part) {
			t.Errorf("falta %s em %s", part, got)
		}
	}
	if strings.Contains(got, `"source":"system"`) {
		t.Errorf("o filtro não valeu: %s", got)
	}

	wantError(t, f.do("GET", "/api/runs?source=x", ""), http.StatusBadRequest, "invalid_source")
	wantError(t, f.do("GET", "/api/runs?cursor=x", ""), http.StatusBadRequest, "invalid_cursor")
	wantError(t, f.do("GET", "/api/runs?limit=-1", ""), http.StatusBadRequest, "invalid_limit")
}

// brokenStore falha ou entra em pânico, conforme a chamada.
type brokenStore struct{ Store }

func (brokenStore) ListRuns(context.Context, string, store.RunFilter) ([]domain.Run, string, error) {
	return nil, "", errors.New("detalhe do banco")
}

func (brokenStore) ListConversations(context.Context, string, store.Page) ([]domain.Conversation, string, error) {
	panic("detalhe do pânico")
}

func TestInternalErrorsAndLogs(t *testing.T) {
	f := newFixture(t)
	f.options.Store = brokenStore{f.store}
	f.build()

	for _, target := range []string{"/api/runs?cursor=segredo-na-query", "/api/conversations"} {
		w := f.do("GET", target, "")
		wantError(t, w, http.StatusInternalServerError, "internal")
		if strings.Contains(w.Body.String(), "detalhe") {
			t.Errorf("vazou o erro: %s", w.Body)
		}
	}
	f.do("POST", "/api/simulate", `{"from":"`+person+`","text":"corpo-secreto"}`)

	logs := f.logs.String()
	for _, part := range []string{`rota="GET /api/runs"`, "status=500", `rota="POST /api/simulate"`,
		"status=200", "duracao=", "detalhe do banco"} {
		if !strings.Contains(logs, part) {
			t.Errorf("falta %q no log:\n%s", part, logs)
		}
	}
	for _, secret := range []string{token, "segredo-na-query", "corpo-secreto", person} {
		if strings.Contains(logs, secret) {
			t.Errorf("o log expõe %q:\n%s", secret, logs)
		}
	}
}

func TestNewAndHTTPServer(t *testing.T) {
	f := newFixture(t)
	for _, broken := range []func(*Options){
		func(o *Options) { o.Token = " " },
		func(o *Options) { o.Tenant = nil },
		func(o *Options) { o.Store = nil },
		func(o *Options) { o.Engine = nil },
	} {
		options := f.options
		broken(&options)
		if _, err := New(options); err == nil {
			t.Error("New aceitou opções incompletas")
		}
	}

	f.options.AgentTimeout = 2 * time.Minute
	server, err := New(f.options)
	if err != nil {
		t.Fatal(err)
	}
	s := server.HTTPServer("127.0.0.1:0")
	if s.WriteTimeout <= f.options.AgentTimeout || s.ReadTimeout == 0 || s.ReadHeaderTimeout == 0 ||
		s.IdleTimeout == 0 || s.Handler == nil {
		t.Errorf("tempos limite: %+v", s)
	}
}
