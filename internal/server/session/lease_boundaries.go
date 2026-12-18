package session

import "github.com/jackc/pgx/v5/pgproto3"

// leaseBoundaries belongs to the session loop. Only count forwarded client
// work: internal exchanges (BEGIN replay, migration) consume their own replies.
type leaseBoundaries struct {
	pendingReady uint64
	extendedOpen bool
}

func (b *leaseBoundaries) sent(msg pgproto3.FrontendMessage) {
	switch msg.(type) {
	case *pgproto3.Query, *pgproto3.FunctionCall:
		b.pendingReady++
	case *pgproto3.Sync:
		b.pendingReady++
		b.extendedOpen = false
	case *pgproto3.Parse, *pgproto3.Bind, *pgproto3.Describe, *pgproto3.Execute, *pgproto3.Close:
		// Flush can expose this work to PostgreSQL before its Sync arrives.
		b.extendedOpen = true
	}
}

// ready consumes one response regardless of transaction status. Only a
// matching idle response at the end of all forwarded work permits detach.
func (b *leaseBoundaries) ready(status byte) bool {
	if b.pendingReady == 0 {
		return false
	}
	b.pendingReady--
	return status == 'I' && b.pendingReady == 0 && !b.extendedOpen
}
