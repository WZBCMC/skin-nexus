//go:build integration

package store

import (
	"testing"
	"time"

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
