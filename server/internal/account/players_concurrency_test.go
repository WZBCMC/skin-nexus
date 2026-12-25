package account

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"skin-nexus/server/internal/plugin"
	"skin-nexus/server/internal/store"
)

func TestReviewRenameRemap(t *testing.T) {
	for _, again := range []bool{false, true} {
		name := "during guard"
		if again {
			name = "also after commit"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			svc, calls := newUnionSyncService(t)
			uid, err := svc.Store.CreateUser(ctx, "rename@example.test", "owner", "x", 2, "")
			if err != nil {
				t.Fatal(err)
			}
			pid, old, err := svc.Store.CreatePlayer(ctx, uid, "Before")
			if err != nil {
				t.Fatal(err)
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			next, later := strings.Repeat("a", 32), strings.Repeat("b", 32)
			svc.CheckGuard = func(ctx context.Context, kind string, p plugin.EventPayload) error {
				if kind != "player.rename.check" || p.Data["oldName"] != "Before" {
					return errors.New("unexpected guard")
				}
				close(entered)
				select {
				case <-resume:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			// A second writer after COMMIT must not alter this response either.
			if again {
				svc.EmitEvent = func(ctx context.Context, _ string, _ plugin.EventPayload) {
					if err := svc.Store.ConvergeUUID(ctx, next, later); err != nil {
						t.Error(err)
					}
				}
			}
			done := make(chan struct{})
			var view PlayerView
			var changed bool
			var e *Error
			go func() {
				defer close(done)
				view, changed, e = svc.RenamePlayer(ctx, uid, pid, "After", CallMeta{})
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatal("guard skipped", e)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			err = svc.Store.ConvergeUUID(ctx, old, next)
			close(resume)
			<-done
			if err != nil || e != nil || !changed || view.UUID != next || view.Name != "After" {
				t.Fatal(err, e, changed, view)
			}
			if len(*calls) != 1 || (*calls)[0] != "rename "+next+" After" {
				t.Fatal("wrong Union identity", *calls)
			}
			want := next
			if again {
				want = later
			}
			if p, err := svc.Store.PlayerByID(ctx, pid); err != nil || p.UUID != want || p.Name != "After" {
				t.Fatal(p, err)
			}
		})
	}
}

func TestReviewPlayerLimit(t *testing.T) {
	for _, mode := range []string{"per user", "site fallback", "limit changed under lock"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			svc, _ := newUnionSyncService(t)
			limit := 1
			if mode == "site fallback" {
				limit = 0
				svc.MaxChars = 1
			}
			if mode == "limit changed under lock" {
				limit = 2
			}
			uid, err := svc.Store.CreateUser(ctx, "limit@example.test", "limited", "x", limit, "")
			if err != nil {
				t.Fatal(err)
			}
			// BEGIN IMMEDIATE holds back both writers. WAL readers can still
			// complete name validation and any pre-transaction checks.
			db := svc.Store.DB()
			gate, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Rollback()
			if limit == 2 {
				if _, err := gate.ExecContext(ctx, "UPDATE users SET player_limit=1 WHERE id=?", uid); err != nil {
					t.Fatal(err)
				}
			}
			sent := make(chan string, 2)
			svc.UnionCreate = func(_ context.Context, uuid, name string) { sent <- uuid }
			type result struct {
				view    PlayerView
				created bool
				err     *Error
			}
			done := make(chan result, 2)
			for _, name := range []string{"First", "Second"} {
				go func() {
					p, created, e := svc.CreatePlayer(ctx, uid, name, CallMeta{})
					done <- result{p, created, e}
				}()
			}
			for db.Stats().InUse < 3 {
				select {
				case got := <-done:
					t.Fatalf("write bypassed barrier: %+v", got)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
			if err := gate.Commit(); err != nil {
				t.Fatal(err)
			}
			a, b := <-done, <-done
			if !a.created {
				a, b = b, a
			}
			if !a.created || a.err != nil || b.created || b.err == nil || b.err.Code != CodeLimit {
				t.Fatal(a.created, a.err, b.created, b.err)
			}
			players, err := svc.Store.PlayersByUID(ctx, uid)
			if err != nil || len(players) != 1 || players[0].UUID != a.view.UUID || len(sent) != 1 || <-sent != a.view.UUID {
				t.Fatal("wrong committed players or publications", players, err)
			}
			if limit != 0 {
				if _, _, err := svc.Store.CreatePlayer(ctx, uid, "Direct"); !errors.Is(err, store.ErrPlayerLimit) {
					t.Fatal("store bypassed quota", err)
				}
			}
		})
	}
}
