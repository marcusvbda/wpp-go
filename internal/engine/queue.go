package engine

import "sync"

// queue executa trabalhos em ordem dentro de cada chave, um por vez, e em
// paralelo entre chaves. Cada chave ocupa uma goroutine só enquanto tem
// trabalho.
type queue struct {
	mu sync.Mutex // protege pending e closed
	// pending tem uma entrada para cada chave com goroutine ativa.
	pending map[string][]func()
	closed  bool
	running sync.WaitGroup
}

func newQueue() *queue {
	return &queue{pending: make(map[string][]func())}
}

// push enfileira sem bloquear. Devolve false depois de close.
func (q *queue) push(key string, job func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	jobs, active := q.pending[key]
	q.pending[key] = append(jobs, job)
	if !active {
		q.running.Add(1)
		go q.drain(key)
	}
	return true
}

func (q *queue) drain(key string) {
	defer q.running.Done()
	for {
		q.mu.Lock()
		jobs := q.pending[key]
		if len(jobs) == 0 {
			delete(q.pending, key)
			q.mu.Unlock()
			return
		}
		q.pending[key] = jobs[1:]
		q.mu.Unlock()
		jobs[0]()
	}
}

// track conta um trabalho feito fora das filas, para close esperar por ele.
func (q *queue) track() (done func(), ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil, false
	}
	q.running.Add(1)
	return q.running.Done, true
}

// close para de aceitar trabalhos; o canal fecha quando todos terminarem.
func (q *queue) close() <-chan struct{} {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()

	idle := make(chan struct{})
	go func() {
		q.running.Wait()
		close(idle)
	}()
	return idle
}
