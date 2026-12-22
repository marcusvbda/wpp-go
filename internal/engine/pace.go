package engine

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	"wpp-go/internal/domain"
)

// limitWindow é a janela deslizante do limite de mensagens por conversa.
const limitWindow = time.Minute

// send envia um texto do bot com o ritmo humano do tenant, esperando antes uma
// vaga no limite por minuto da conversa de destino. before é a última
// conferência, feita imediatamente antes do envio; pode ser nil.
func (e *Engine) send(ctx context.Context, chatID, text string, before func(context.Context) error) (string, error) {
	release, err := e.limiter.acquire(ctx, chatID)
	if err != nil {
		return "", err
	}
	id, err := e.sender.SendText(ctx, chatID, text, domain.SendOptions{
		Delay:      e.delay(),
		Typing:     e.typing(text),
		BeforeSend: before,
	})
	release(err == nil)
	return id, err
}

// delay sorteia a espera entre o mínimo e o máximo, incluídos.
func (e *Engine) delay() time.Duration {
	pace := e.tenant.Pace
	spread := pace.MaxDelay - pace.MinDelay
	if spread <= 0 {
		return pace.MinDelay
	}
	return pace.MinDelay + time.Duration(e.random(int64(spread)+1))
}

// typing é proporcional ao tamanho do texto, até o teto.
func (e *Engine) typing(text string) time.Duration {
	pace := e.tenant.Pace
	return min(time.Duration(utf8.RuneCountInString(text))*pace.TypingPerChar, pace.MaxTyping)
}

// limiter deixa passar até max envios por destino em cada janela. Os envios de
// um mesmo destino são feitos um por vez; quem não tem vaga espera.
type limiter struct {
	max   int
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	mu    sync.Mutex // protege chats
	chats map[string]*chatWindow
}

type chatWindow struct {
	turn chan struct{} // capacidade 1: de quem é a vez
	sent []time.Time   // só quem tem a vez lê e escreve
}

func newLimiter(max int, now func() time.Time, sleep func(context.Context, time.Duration) error) *limiter {
	return &limiter{max: max, now: now, sleep: sleep, chats: make(map[string]*chatWindow)}
}

// acquire espera a vez e a vaga. release precisa ser chamada, e diz se a
// mensagem saiu: só as que saíram contam.
func (l *limiter) acquire(ctx context.Context, chatID string) (release func(sent bool), err error) {
	l.mu.Lock()
	w := l.chats[chatID]
	if w == nil {
		w = &chatWindow{turn: make(chan struct{}, 1)}
		l.chats[chatID] = w
	}
	l.mu.Unlock()

	select {
	case w.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	for {
		now := l.now()
		for len(w.sent) > 0 && now.Sub(w.sent[0]) >= limitWindow {
			w.sent = w.sent[1:]
		}
		if l.max <= 0 || len(w.sent) < l.max {
			break
		}
		if err := l.sleep(ctx, w.sent[0].Add(limitWindow).Sub(now)); err != nil {
			<-w.turn
			return nil, err
		}
	}
	return func(sent bool) {
		if sent {
			w.sent = append(w.sent, l.now())
		}
		<-w.turn
	}, nil
}

// sleep espera d ou o fim de ctx.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
