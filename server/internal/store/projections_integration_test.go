//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"skin-nexus/server/internal/dialect"
	"skin-nexus/server/internal/ygg"
)

func TestIntegrationSlotAndDeleteInterleaving(t *testing.T) {
	checkSlotAndDelete(t, openTestStore(t))
}

func TestIntegrationProfilesJoinsAndCards(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	uid := seedUser(t, s)
	_, uuid, err := s.CreatePlayer(ctx, uid, "Projection")
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := s.LookupProfiles(ctx, []string{"PROJECTION", "missing", "projection"})
	if err != nil || len(profiles) != 2 || profiles[0].UUID != uuid || profiles[1].UUID != uuid {
		t.Fatal(profiles, err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, server := range []string{"srv", "SRV"} {
		if err := s.SaveJoin(ctx, ygg.JoinSession{UUID: uuid, ServerID: server, ServerIP: "2001:db8::1", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	j, err := s.MatchLiveJoin(ctx, uuid, "srv", now, func(ip string) bool { return ip == "2001:db8::1" })
	if err != nil || j.ServerID != "srv" {
		t.Fatal(j, err)
	}
	id, err := s.AddTexture(ctx, uid, "skin", hashOf("ab"), "default", TextureMeta{Description: "public", DetailMD: "text"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTexturePrivate(ctx, uid, "skin", hashOf("bc"), "default", TextureMeta{}); err != nil {
		t.Fatal(err)
	}
	if cards, err := s.FeaturedCards(ctx); err != nil || len(cards) != 1 || cards[0].TID != id {
		t.Fatal(cards, err)
	}
	if rows, n, err := s.SkinlibList(ctx, SkinlibOpts{CardsOnly: true, PublicOnly: true, Keyword: "public"}); err != nil || len(rows) != 1 || n != 1 || rows[0].DetailMD != "" {
		t.Fatal(rows, n, err)
	}
}

func TestIntegrationReferenceDeletionOrder(t *testing.T) {
	checkReferenceDeletionOrder(t, openTestStore(t))
}

// Stop wear exactly between its player and closet locks. While account
// deletion waits for the player, the closet must still be available to wear.
// Reversing the deletion order makes one of the two statements deadlock.
func TestIntegrationPlayerBeforeCloset(t *testing.T) {
	s := openTestStore(t)
	if s.Engine() == dialect.SQLite {
		t.Skip("SQLite acquires its writer at BEGIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	uid := seedUser(t, s)
	pid, _, err := s.CreatePlayer(ctx, uid, "LockOrder")
	if err != nil {
		t.Fatal(err)
	}
	tid, err := s.AddTexture(ctx, uid, "skin", hashOf("lock-order"), "default", TextureMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddClosetEntry(ctx, uid, tid, ""); err != nil {
		t.Fatal(err)
	}
	wear, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wear.Rollback()
	if _, _, _, err := lockTexture(ctx, wear, tid); err != nil {
		t.Fatal(err)
	}
	if err := lockPlayer(ctx, wear, pid); err != nil {
		t.Fatal(err)
	}
	erase, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer erase.Rollback()
	if err := lockUser(ctx, erase, uid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if err := deleteUserTx(ctx, erase, uid); err != nil {
			done <- err
			return
		}
		done <- erase.Commit()
	}()
	select {
	case err := <-done:
		t.Fatal("account deletion bypassed locked player", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := s.setSlotTx(ctx, wear, pid, uid, "skin", tid, true); err != nil {
		t.Fatal("closet unavailable to wear", err)
	}
	if err := wear.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal("deletion failed", err)
	}
	if _, err := s.AddClosetEntry(ctx, uid, tid, ""); err != ErrNotFound {
		t.Fatal("recreated deleted closet", err)
	}
}
