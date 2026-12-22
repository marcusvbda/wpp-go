package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"wpp-go/internal/config"
)

const (
	maxBodyBytes = 1 << 20
	maxRedirects = 10
)

func httpSource(source config.Source) Func {
	if source.TokenEnv != "" && os.Getenv(source.TokenEnv) == "" {
		slog.Warn("fonte sem token: a variável de ambiente está vazia", "fonte", source.Name, "variavel", source.TokenEnv)
	}
	if source.Timeout <= 0 {
		source.Timeout = config.DefaultSourceTimeout
	}
	client := &http.Client{CheckRedirect: keepTokenOnHost(source.AuthHeader)}

	return func(ctx context.Context, _ Call, args json.RawMessage) (Result, error) {
		content, err := fetch(ctx, client, source, args)
		if err != nil {
			return unconfirmed("não foi possível consultar a fonte agora."), err
		}
		return Result{Text: limitContent(content), OK: true}, nil
	}
}

// keepTokenOnHost tira o token de um redirecionamento que saia do host
// configurado ou que passe de https para http. O cliente padrão não faz isso com
// cabeçalhos próprios.
func keepTokenOnHost(header string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("redirecionamentos demais")
		}
		first := via[0].URL
		if header != "" && (req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https")) {
			req.Header.Del(header)
		}
		return nil
	}
}

// fetch faz o GET e devolve o conteúdo para o modelo. Os erros não citam a URL,
// que leva o que a pessoa informou e pode levar chaves na query.
func fetch(ctx context.Context, client *http.Client, source config.Source, args json.RawMessage) (string, error) {
	var values map[string]string
	if err := json.Unmarshal(args, &values); err != nil {
		return "", errors.New("os parâmetros precisam ser textos")
	}
	target, err := sourceURL(source, values)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, source.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", errors.New("URL da fonte inválida")
	}
	req.Header.Set("Accept", "application/json")
	if source.AuthHeader != "" {
		token := os.Getenv(source.TokenEnv)
		if token == "" {
			return "", fmt.Errorf("variável de ambiente %s não definida", source.TokenEnv)
		}
		req.Header.Set(source.AuthHeader, token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", requestError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("a fonte respondeu com status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return "", requestError(err)
	}
	if len(body) > maxBodyBytes {
		return "", errors.New("a fonte devolveu mais de 1 MB")
	}
	return selectContent(body, source.Path)
}

func requestError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("tempo esgotado ao consultar a fonte")
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	return fmt.Errorf("falha ao consultar a fonte: %w", err)
}

// sourceURL põe os parâmetros nos marcadores {nome} do caminho e o restante na
// query, sempre escapados. Host e caminho fixo vêm só da configuração.
func sourceURL(source config.Source, values map[string]string) (string, error) {
	u, err := url.Parse(source.URL)
	if err != nil {
		return "", errors.New("URL da fonte inválida")
	}
	// A troca é feita no caminho já escapado, para uma "/" informada continuar
	// sendo %2F. Nele, {nome} aparece como %7Bnome%7D.
	template := u.EscapedPath()
	var pairs []string
	query := u.Query()
	added := false
	for name, value := range values {
		marker := "%7B" + name + "%7D"
		if strings.Contains(template, marker) {
			pairs = append(pairs, marker, url.PathEscape(value))
		} else if value != "" {
			query.Set(name, value)
			added = true
		}
	}
	u.RawPath = strings.NewReplacer(pairs...).Replace(template)
	if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
		return "", errors.New("URL da fonte inválida")
	}
	// "." e ".." passam pelo escape e mudariam o caminho.
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return "", errors.New("parâmetro inválido para o caminho da fonte")
		}
	}
	if added {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

// selectContent devolve o corpo, ou só o trecho apontado por path (chaves e
// índices de lista separados por ponto).
func selectContent(body []byte, path string) (string, error) {
	if path != "" {
		raw := json.RawMessage(body)
		for key := range strings.SplitSeq(path, ".") {
			next, ok := child(raw, key)
			if !ok {
				return "", fmt.Errorf("o caminho %q não existe na resposta da fonte", path)
			}
			raw = next
		}
		body = raw
	}
	var compact bytes.Buffer
	if json.Compact(&compact, body) == nil {
		body = compact.Bytes()
	}
	text := strings.TrimSpace(string(body))
	if text == "" || text == "null" || !utf8.ValidString(text) {
		return "", errors.New("a fonte não devolveu um texto utilizável")
	}
	return text, nil
}

func child(raw json.RawMessage, key string) (json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil {
		value, ok := object[key]
		return value, ok
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(list) {
			return list[i], true
		}
	}
	return nil, false
}
