package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"wpp-go/internal/engine"
	"wpp-go/internal/store"
)

const (
	maxBodyBytes = 64 << 10
	// maxTextChars é o maior texto aceito numa resposta humana ou no simulador.
	maxTextChars = 4096
)

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (s *Server) respond(w http.ResponseWriter, status int, body any) {
	// O JSON é gerado antes do status, para uma falha ainda poder virar 500.
	data, err := json.Marshal(body)
	if err != nil {
		s.log.Error("falha ao gerar o JSON da resposta", "erro", err)
		s.internalError(w)
		return
	}
	writeJSON(w, status, data)
}

func (s *Server) fail(w http.ResponseWriter, status int, code, message string) {
	s.respond(w, status, errorBody{errorDetail{code, message}})
}

func (s *Server) internalError(w http.ResponseWriter) {
	writeJSON(w, http.StatusInternalServerError,
		[]byte(`{"error":{"code":"internal","message":"erro interno"}}`))
}

func writeJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n')) // o cliente pode ter desistido
}

// failWith traduz um erro do motor ou do store. Os não previstos vão para o log
// e saem sem detalhes.
func (s *Server) failWith(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.fail(w, http.StatusNotFound, "not_found", "conversa não encontrada")
	case errors.Is(err, store.ErrInvalidCursor):
		s.fail(w, http.StatusBadRequest, "invalid_cursor", "cursor de paginação inválido")
	case errors.Is(err, engine.ErrEmptyText):
		s.fail(w, http.StatusBadRequest, "invalid_text", "o texto é obrigatório")
	case errors.Is(err, engine.ErrInvalidPhone):
		s.fail(w, http.StatusBadRequest, "invalid_phone", "telefone inválido")
	case errors.Is(err, engine.ErrSimulatorConversation):
		s.fail(w, http.StatusConflict, "simulator_conversation",
			"conversa do simulador: não há para onde enviar")
	case errors.Is(err, engine.ErrNotConnected):
		s.fail(w, http.StatusServiceUnavailable, "whatsapp_unavailable",
			"WhatsApp desligado ou desconectado")
	case errors.Is(err, engine.ErrClosed):
		s.fail(w, http.StatusServiceUnavailable, "shutting_down", "o serviço está encerrando")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.fail(w, http.StatusServiceUnavailable, "timeout", "o prazo da requisição acabou")
	default:
		s.log.Error("falha ao atender a requisição", "erro", err)
		s.internalError(w)
	}
}

// decode lê o corpo, que precisa ser um único objeto JSON só com os campos de
// dst. Em caso de problema, responde e devolve falso.
func (s *Server) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		s.fail(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"envie o corpo com Content-Type: application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err = dec.Decode(dst); err == nil {
		// Nada pode vir depois do objeto.
		if _, err = dec.Token(); errors.Is(err, io.EOF) {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		s.fail(w, http.StatusRequestEntityTooLarge, "body_too_large", "o corpo passa de 64 KB")
		return false
	}
	s.fail(w, http.StatusBadRequest, "invalid_body",
		"corpo inválido: use um objeto JSON só com os campos previstos")
	return false
}

// validText confere o texto de um envio. Em caso de problema, responde e devolve
// falso.
func (s *Server) validText(w http.ResponseWriter, text string) bool {
	switch {
	case strings.TrimSpace(text) == "":
		s.failWith(w, engine.ErrEmptyText)
	case utf8.RuneCountInString(text) > maxTextChars:
		s.fail(w, http.StatusBadRequest, "text_too_long",
			fmt.Sprintf("o texto passa de %d caracteres", maxTextChars))
	default:
		return true
	}
	return false
}
