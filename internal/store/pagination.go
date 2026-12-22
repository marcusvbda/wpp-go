package store

const (
	defaultPageLimit = 50
	maxPageLimit     = 200
)

// Page pede um trecho de uma listagem.
type Page struct {
	// Limit é o máximo de itens: zero ou menos vale 50, e o teto é 200.
	Limit int
	// Cursor é o que a página anterior devolveu; vazio pede a primeira.
	Cursor string
}

func (p Page) limit() int {
	switch {
	case p.Limit <= 0:
		return defaultPageLimit
	case p.Limit > maxPageLimit:
		return maxPageLimit
	default:
		return p.Limit
	}
}

// cut recebe até limit+1 itens e devolve a página e o cursor da próxima, vazio
// quando não há mais nada.
func cut[T any](items []T, limit int, cursor func(T) string) ([]T, string) {
	if len(items) <= limit {
		return items, ""
	}
	items = items[:limit]
	return items, cursor(items[limit-1])
}
