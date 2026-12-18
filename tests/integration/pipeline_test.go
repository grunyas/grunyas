//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/grunyas/grunyas/config"
	"github.com/jackc/pgx/v5/pgproto3"
)

func TestPipelinedSimpleQueries(t *testing.T) {
	env := loadTestEnv(t)
	addr, stop := startProxyWithPoolMode(t, env, config.PoolModeTransaction)
	defer stop()
	client := newTestClient(t, addr, env)
	defer client.close()
	if err := client.conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	client.fe.Send(&pgproto3.Query{String: "SELECT 1"})
	client.fe.Send(&pgproto3.Query{String: "SELECT 2"})
	if err := client.fe.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"1", "2"} {
		runSteps(t, client, []step{
			sStep(expectRowDescriptionInt4),
			sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectDataRowValues(t, msg, value) }),
			sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectCommandComplete(t, msg, "SELECT 1") }),
			sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectReadyForQuery(t, msg, 'I') }),
		})
	}
}

func TestPipelinedErrorBeforeSync(t *testing.T) {
	env := loadTestEnv(t)
	addr, stop := startProxyWithPoolMode(t, env, config.PoolModeTransaction)
	defer stop()
	client := newTestClient(t, addr, env)
	defer client.close()
	if err := client.conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"SELEC 1", "SELECT 2"} {
		client.fe.Send(&pgproto3.Parse{Query: sql})
		client.fe.Send(&pgproto3.Bind{})
		client.fe.Send(&pgproto3.Execute{})
		client.fe.Send(&pgproto3.Sync{})
	}
	if err := client.fe.Flush(); err != nil {
		t.Fatal(err)
	}
	// A parse error discards Bind and Execute only up to the first Sync.
	runSteps(t, client, []step{
		sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectErrorResponseCode(t, msg, "42601") }),
		sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectReadyForQuery(t, msg, 'I') }),
		sStep(expectParseComplete),
		sStep(expectBindComplete),
		sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectDataRowValues(t, msg, "2") }),
		sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectCommandComplete(t, msg, "SELECT 1") }),
		sStep(func(t *testing.T, msg pgproto3.BackendMessage) { expectReadyForQuery(t, msg, 'I') }),
	})
}

func TestPipelinedSyncGroups(t *testing.T) {
	env := loadTestEnv(t)
	for _, mode := range []config.PoolMode{config.PoolModeSession, config.PoolModeTransaction} {
		t.Run(string(mode), func(t *testing.T) {
			addr, stop := startProxyWithPoolMode(t, env, mode)
			defer stop()
			client := newTestClient(t, addr, env)
			defer client.close()

			if err := client.conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			// Queue both independent groups in one write, without waiting for either result.
			for _, sql := range []string{"SELECT 1", "SELECT 2"} {
				client.fe.Send(&pgproto3.Parse{Query: sql})
				client.fe.Send(&pgproto3.Bind{})
				client.fe.Send(&pgproto3.Execute{})
				client.fe.Send(&pgproto3.Sync{})
			}
			if err := client.fe.Flush(); err != nil {
				t.Fatal(err)
			}

			for _, value := range []string{"1", "2"} {
				receive := func(want string) pgproto3.BackendMessage {
					t.Helper()
					msg, err := client.fe.Receive()
					if err != nil {
						t.Fatalf("SELECT %s: waiting for %s: %v", value, want, err)
					}
					return msg
				}
				expectParseComplete(t, receive("ParseComplete"))
				expectBindComplete(t, receive("BindComplete"))
				expectDataRowValues(t, receive("DataRow"), value)
				expectCommandComplete(t, receive("CommandComplete"), "SELECT 1")
				expectReadyForQuery(t, receive("ReadyForQuery"), 'I')
				t.Logf("received row %s and ReadyForQuery(I)", value)
			}
		})
	}
}
