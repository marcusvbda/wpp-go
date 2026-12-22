package whatsapp

import (
	"sync"
	"time"

	"wpp-go/internal/domain"
)

// Disabled informa a sessão quando o WhatsApp está desligado.
type Disabled struct{}

// Status devolve sempre o estado disabled.
func (Disabled) Status() domain.SessionStatus {
	return domain.SessionStatus{State: domain.SessionDisabled}
}

// sessionTracker é a máquina de estados da sessão, com o alerta de desconexão.
type sessionTracker struct {
	alertAfter time.Duration
	onEvent    func(domain.SessionEvent)

	// Trocados nos testes.
	now       func() time.Time
	afterFunc func(time.Duration, func()) (stop func() bool)

	// emitting é travado antes de mu e mantido durante o callback, para os
	// eventos saírem na ordem das mudanças sem impedir a leitura do estado.
	emitting sync.Mutex

	mu     sync.Mutex // protege os campos abaixo
	status domain.SessionStatus
	// final indica que nada mais muda o estado, salvo uma nova conexão.
	final   bool
	stopped bool
	// alerted vale até a próxima conexão: um alerta por desconexão.
	alerted   bool
	stopTimer func() bool
	// timerID invalida o temporizador que disparou enquanto era desarmado.
	timerID int
}

func newSessionTracker(alertAfter time.Duration, onEvent func(domain.SessionEvent)) *sessionTracker {
	return &sessionTracker{
		alertAfter: alertAfter,
		onEvent:    onEvent,
		now:        time.Now,
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
		status: domain.SessionStatus{State: domain.SessionDisconnected, Since: time.Now()},
	}
}

func (s *sessionTracker) snapshot() domain.SessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// update aplica change com o estado travado e emite o evento que ela devolver.
func (s *sessionTracker) update(change func() (domain.SessionEvent, bool)) {
	s.emitting.Lock()
	defer s.emitting.Unlock()

	s.mu.Lock()
	var event domain.SessionEvent
	var emit bool
	if !s.stopped {
		event, emit = change()
	}
	s.mu.Unlock()

	if emit && s.onEvent != nil {
		s.onEvent(event)
	}
}

// set muda o estado; Since só avança quando o estado muda. Exige mu.
func (s *sessionTracker) set(state domain.SessionState, reason string) (domain.SessionEvent, bool) {
	if s.status.State == state {
		return domain.SessionEvent{}, false
	}
	s.status.State = state
	s.status.Since = s.now()
	return domain.SessionEvent{SessionStatus: s.status, Reason: reason}, true
}

func (s *sessionTracker) connected(phone string) {
	s.update(func() (domain.SessionEvent, bool) {
		s.disarm()
		s.final, s.alerted = false, false
		s.status.Phone = phone
		return s.set(domain.SessionConnected, "")
	})
}

func (s *sessionTracker) connecting(phone string) {
	s.update(func() (domain.SessionEvent, bool) {
		if s.final {
			return domain.SessionEvent{}, false
		}
		s.status.Phone = phone
		s.arm()
		return s.set(domain.SessionConnecting, "")
	})
}

func (s *sessionTracker) awaitingPairing(reason string) {
	s.update(func() (domain.SessionEvent, bool) {
		if s.final {
			return domain.SessionEvent{}, false
		}
		s.disarm()
		return s.set(domain.SessionAwaitingPairing, reason)
	})
}

// disconnected registra uma queda que a biblioteca vai tentar resolver.
func (s *sessionTracker) disconnected(reason string) {
	s.update(func() (domain.SessionEvent, bool) {
		// Sem pareamento não há conexão a perder.
		if s.final || s.status.State == domain.SessionAwaitingPairing {
			return domain.SessionEvent{}, false
		}
		s.arm()
		return s.set(domain.SessionDisconnected, reason)
	})
}

// permanent registra uma desconexão sem volta automática.
func (s *sessionTracker) permanent(state domain.SessionState, reason string) {
	s.update(func() (domain.SessionEvent, bool) {
		if s.final {
			return domain.SessionEvent{}, false
		}
		s.disarm()
		s.final = true
		if s.status.State != state {
			s.status.State, s.status.Since = state, s.now()
		}
		// Emitido mesmo sem mudar de estado: quem ouve precisa saber que
		// acabaram as tentativas.
		return domain.SessionEvent{SessionStatus: s.status, Reason: reason, Permanent: true}, true
	})
}

// stop registra o encerramento; depois dele nada muda nem é emitido.
func (s *sessionTracker) stop(reason string) {
	s.update(func() (domain.SessionEvent, bool) {
		s.disarm()
		s.stopped = true
		if s.final {
			return domain.SessionEvent{}, false
		}
		return s.set(domain.SessionDisconnected, reason)
	})
}

// arm inicia a contagem do alerta, se ainda não começou. Exige mu.
func (s *sessionTracker) arm() {
	if s.alerted || s.stopTimer != nil {
		return
	}
	s.timerID++
	id := s.timerID
	s.stopTimer = s.afterFunc(s.alertAfter, func() { s.alert(id) })
}

// disarm cancela a contagem. Exige mu.
func (s *sessionTracker) disarm() {
	if s.stopTimer != nil {
		s.stopTimer()
		s.stopTimer = nil
	}
	s.timerID++
}

func (s *sessionTracker) alert(id int) {
	s.update(func() (domain.SessionEvent, bool) {
		if id != s.timerID {
			return domain.SessionEvent{}, false
		}
		s.stopTimer = nil
		s.alerted = true
		return domain.SessionEvent{
			SessionStatus: s.status,
			Reason:        "desconectado há mais de " + s.alertAfter.String(),
			Prolonged:     true,
		}, true
	})
}
