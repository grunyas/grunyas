package session

import (
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunyas/grunyas/config"
	"github.com/grunyas/grunyas/internal/server/types"
	"github.com/jackc/pgx/v5/pgproto3"
)

func TestLeaseBoundaries(t *testing.T) {
	var b leaseBoundaries
	if b.ready('I') {
		t.Fatal("unsolicited ReadyForQuery must not cause detach")
	}
	b.sent(&pgproto3.FunctionCall{})
	if !b.ready('I') {
		t.Fatal("function call should complete without a separate Sync")
	}
	b.sent(&pgproto3.Query{String: "BEGIN"})
	if b.ready('T') {
		t.Fatal("open transaction must retain the lease")
	}
	b.sent(&pgproto3.Sync{})
	if b.ready('E') {
		t.Fatal("failed transaction must retain the lease")
	}
	b.sent(&pgproto3.Query{String: "ROLLBACK"})
	b.sent(&pgproto3.Query{String: "SELECT 1"})
	if b.ready('I') || !b.ready('I') {
		t.Fatal("only the last idle response should allow detach")
	}
	b.sent(&pgproto3.Sync{})
	b.sent(&pgproto3.Parse{Query: "SELECT 2"})
	b.sent(&pgproto3.Flush{})
	if b.ready('I') {
		t.Fatal("Flush must not close an unfinished extended group")
	}
	b.sent(&pgproto3.Sync{})
	if !b.ready('I') {
		t.Fatal("final Sync should allow detach")
	}
}

type pipelineUpstream struct {
	*mockUpstream
	flushed chan struct{}
}

func (u *pipelineUpstream) Flush() error {
	select {
	case u.flushed <- struct{}{}:
	default:
	}
	return nil
}

func TestTransactionPoolingDisconnectBeforeSync(t *testing.T) {
	cfg := config.Default()
	cfg.ServerConfig.Ports["write"] = config.PortConfig{PoolMode: "transaction"}
	var releases atomic.Int32
	up := &pipelineUpstream{mockUpstream: &mockUpstream{}, flushed: make(chan struct{}, 1)}
	up.releaseFunc = func() { releases.Add(1) }
	_, conn, done, cleanup, _ := startSessionWithConfig(t, t.Context(), cfg, up.mockUpstream, func() (types.UpstreamClientInterface, error) {
		return up, nil
	})
	defer cleanup()
	fe := pgproto3.NewFrontend(conn, conn)
	fe.Send(&pgproto3.Parse{Query: "SELECT 1"})
	fe.Send(&pgproto3.Flush{})
	if err := fe.Flush(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-up.flushed:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive Flush")
	}
	_ = conn.Close()
	waitDone(t, done)
	if n := releases.Load(); n != 1 {
		t.Fatalf("expected one cleanup without Sync, got %d", n)
	}
}

func TestTransactionPoolingPipelinedSyncGroups(t *testing.T) {
	cfg := config.Default()
	cfg.ServerConfig.PoolMode = config.PoolModeTransaction
	cfg.ServerConfig.Ports = map[string]config.PortConfig{
		"write": {PoolMode: "transaction"},
	}

	var acquisitions, releases atomic.Int32
	up := &pipelineUpstream{mockUpstream: &mockUpstream{}, flushed: make(chan struct{}, 2)}
	up.releaseFunc = func() { releases.Add(1) }
	_, conn, done, cleanup, _ := startSessionWithConfig(t, t.Context(), cfg, up.mockUpstream, func() (types.UpstreamClientInterface, error) {
		acquisitions.Add(1)
		return up, nil
	})
	defer waitDone(t, done)
	defer cleanup()

	fe := pgproto3.NewFrontend(conn, conn)
	for _, sql := range []string{"SELECT 1", "SELECT 2"} {
		fe.Send(&pgproto3.Parse{Query: sql})
		fe.Send(&pgproto3.Bind{})
		fe.Send(&pgproto3.Execute{})
		fe.Send(&pgproto3.Sync{})
	}
	if err := fe.Flush(); err != nil {
		t.Fatal(err)
	}

	// Neither reply can arrive until both Syncs have reached the same backend.
	for i := 1; i <= 2; i++ {
		select {
		case <-up.flushed:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for upstream Sync %d", i)
		}
	}
	if n := acquisitions.Load(); n != 1 {
		t.Fatalf("expected one backend acquisition, got %d", n)
	}

	for _, value := range []string{"1", "2"} {
		want := []pgproto3.BackendMessage{
			&pgproto3.ParseComplete{},
			&pgproto3.BindComplete{},
			&pgproto3.DataRow{Values: [][]byte{[]byte(value)}},
			&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")},
			&pgproto3.ReadyForQuery{TxStatus: 'I'},
		}
		up.enqueue(want...)
		for _, expected := range want {
			got, err := recvWithTimeout(t, fe, conn, time.Second)
			if err != nil {
				t.Fatalf("SELECT %s: waiting for %T: %v (backend releases: %d, unread replies: %d)", value, expected, err, releases.Load(), len(up.responses))
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("SELECT %s: got %#v, want %#v", value, got, expected)
			}
		}
		t.Logf("client received row %s and ReadyForQuery(I)", value)
	}
	waitForCount(t, &releases, 1)
	if n := releases.Load(); n != 1 {
		t.Fatalf("expected one release after both groups, got %d", n)
	}
}
