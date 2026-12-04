package data

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two pods share each store that pods share (memory is one process's own).
// One pod takes a turn at a time, outcomes land in claim order (a slow
// failed poll never lands after a newer success), dead polls in a row
// still add up when every poll outlasts the next claim, and a PostgreSQL
// pool of one connection runs whole turns and counter pushes: what a
// lock's holder reads and writes goes through it.
func TestSharedStateRegistry_TurnsAcrossPods(t *testing.T) {
	stores := []struct {
		name string
		open func(t *testing.T) Connector
	}{
		{"dynamodb", func(t *testing.T) Connector {
			_, c := newReadyDynamoConnector(t, ddbConnectorConfig(sharedDynamoEndpoint(t)))
			return c
		}},
		{"redis", func(t *testing.T) Connector {
			_, c, _ := newReadyRedisConnector(t, nil)
			return c
		}},
		{"postgresql with one connection", func(t *testing.T) Connector {
			cfg := pgConnectorConfig(sharedPostgresURI(t), newPgTable("pg_turns"))
			cfg.MinConns, cfg.MaxConns = 1, 1
			_, c := newReadyPgConnector(t, cfg)
			return c
		}},
	}
	for _, store := range stores {
		t.Run(store.name, func(t *testing.T) {
			c := store.open(t)
			logger := zerolog.New(io.Discard)
			pod := func(id string) *sharedStateRegistry {
				return &sharedStateRegistry{
					appCtx:          t.Context(),
					logger:          &logger,
					clusterKey:      "turns",
					instanceId:      id,
					connector:       c,
					fallbackTimeout: time.Second,
					lockTtl:         4 * time.Second,
					lockMaxWait:     time.Second,
					updateMaxWait:   50 * time.Millisecond,
					initializer:     util.NewInitializer(t.Context(), &logger, nil),
				}
			}
			a, b := pod("a"), pod("b")
			ctx := context.Background()
			const key, every = "svm-turn/rpc1", 500 * time.Millisecond

			ta := a.TakeTurn(ctx, key, every)
			require.True(t, ta.Taken)
			require.NotZero(t, ta.Claim, "the claim is stored")
			tb := b.TakeTurn(ctx, key, every)
			assert.False(t, tb.Taken, "a's turn stands for every")
			assert.True(t, tb.Known)

			// a's poll is slow: b takes the next turn and its poll answers first.
			time.Sleep(every)
			tb = b.TakeTurn(ctx, key, every)
			require.True(t, tb.Taken)
			require.Greater(t, tb.Claim, ta.Claim)
			n, ok := b.EndTurn(ctx, key, tb.Claim, false)
			require.True(t, ok)
			assert.Equal(t, 0, n)
			n, ok = a.EndTurn(ctx, key, ta.Claim, true)
			require.True(t, ok)
			assert.Equal(t, 0, n, "a's older failure lands after b's newer success")

			// The upstream dies, and each poll outlasts the next claim.
			time.Sleep(every)
			t1 := a.TakeTurn(ctx, key, every)
			time.Sleep(every)
			t2 := b.TakeTurn(ctx, key, every)
			require.True(t, t1.Taken && t2.Taken)
			n, _ = a.EndTurn(ctx, key, t1.Claim, true)
			assert.Equal(t, 1, n)
			n, _ = b.EndTurn(ctx, key, t2.Claim, true)
			assert.Equal(t, 2, n, "dead polls in a row add up across pods")

			_, ok = a.EndTurn(ctx, key, 0, true)
			assert.False(t, ok, "an outcome with no claim stays the pod's own")
			assert.Equal(t, 2, b.TakeTurn(ctx, key, every).FailedInARow, "a pod that finds a peer's turn reads the shared count")

			a.GetCounterInt64("head", 0).TryUpdate(ctx, 42, time.Now())
			assert.Eventually(t, func() bool {
				raw, err := c.Get(ctx, ConnectorMainIndex, "turns/head", "value", nil)
				if err != nil {
					return false
				}
				st, ok := parseCounterState("turns/head", raw)
				return ok && st.Value == 42
			}, 5*time.Second, 20*time.Millisecond, "the counter's push stores its value under its lock")
		})
	}
}
