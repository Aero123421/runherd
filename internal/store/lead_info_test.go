package store_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestLeadInfoParsingAndReservedKey(t *testing.T) {
	t.Run("sqlite_reserved_and_empty", func(t *testing.T) {
		db := storetest.Open(t)
		ctx := t.Context()

		if err := db.Set(ctx, store.LeadInfoKey, []byte("{}")); err == nil {
			t.Fatal("Set allowed reserved lead.info")
		}
		if err := db.Set(ctx, store.LeadInfoKey, nil); err == nil {
			t.Fatal("Set(nil) allowed reserved lead.info")
		}
		if _, err := db.CompareAndSet(ctx, store.LeadInfoKey, nil, []byte("{}")); err == nil {
			t.Fatal("CompareAndSet allowed reserved lead.info")
		}
		if err := db.PutValuesIfAbsent(ctx, map[string][]byte{store.LeadInfoKey: []byte("{}")}); err == nil {
			t.Fatal("PutValuesIfAbsent allowed reserved lead.info")
		}
		if _, err := db.ActivateImageWithKV(ctx, "missing", store.LeadInfoKey, []byte("{}")); err == nil {
			t.Fatal("ActivateImageWithKV allowed reserved lead.info")
		}

		// SQLite has no standby election, so LeadInfo reports absent.
		info, ok, err := db.LeadInfo(ctx)
		if err != nil || ok || info != (api.LeaderInfo{}) {
			t.Fatalf("SQLite LeadInfo = (%+v, %v, %v), want zero/false/nil", info, ok, err)
		}
	})

	t.Run("parse_fresh_and_stale_hints", func(t *testing.T) {
		since := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		tok := []byte("secret-fencing-token")
		raw, err := json.Marshal(store.StoredLeadInfo{
			LeaderInfo: api.LeaderInfo{
				Hostname: "rh1.example.com",
				APIURL:   "https://rh1.example.com:7443",
				UIURL:    "https://rh1.example.com",
				Mode:     "normal",
				Since:    since,
			},
			TokenHash: store.HashLeadToken(tok),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Matching token -> fresh, and internal token_hash is not exposed in JSON.
		got, err := store.ParseLeadInfo(raw, tok)
		if err != nil {
			t.Fatalf("ParseLeadInfo(matching): %v", err)
		}
		if got.Stale || got.Hostname != "rh1.example.com" || got.APIURL != "https://rh1.example.com:7443" || got.UIURL != "https://rh1.example.com" || got.Mode != "normal" || !got.Since.Equal(since) {
			t.Fatalf("got %+v", got)
		}
		outJSON, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(outJSON), "token_hash") || strings.Contains(string(outJSON), "secret-fencing-token") {
			t.Fatalf("leaked internal token data in LeaderInfo JSON: %s", outJSON)
		}

		// Different token (e.g. older peer replaced lead.token) -> stale.
		stale, err := store.ParseLeadInfo(raw, []byte("older-peer-token"))
		if err != nil {
			t.Fatalf("ParseLeadInfo(mismatch): %v", err)
		}
		if !stale.Stale || stale.Hostname != "rh1.example.com" {
			t.Fatalf("expected stale hint, got %+v", stale)
		}

		// Empty token -> stale.
		emptyTok, err := store.ParseLeadInfo(raw, nil)
		if err != nil || !emptyTok.Stale {
			t.Fatalf("expected stale hint with empty token, got (%+v, %v)", emptyTok, err)
		}

		// Missing token_hash -> stale.
		noHashRaw, _ := json.Marshal(api.LeaderInfo{Hostname: "rh1", Mode: "normal", Since: since})
		noHash, err := store.ParseLeadInfo(noHashRaw, tok)
		if err != nil || !noHash.Stale {
			t.Fatalf("expected stale hint without token_hash, got (%+v, %v)", noHash, err)
		}

		// Malformed JSON -> error.
		if _, err := store.ParseLeadInfo([]byte("{bad"), tok); err == nil {
			t.Fatal("expected error for malformed lead.info JSON")
		}

		// Recovery mode is preserved.
		recRaw, _ := json.Marshal(store.StoredLeadInfo{
			LeaderInfo: api.LeaderInfo{Hostname: "rh-rec", Mode: "recovery", Since: since},
			TokenHash:  store.HashLeadToken(tok),
		})
		rec, err := store.ParseLeadInfo(recRaw, tok)
		if err != nil || rec.Stale || rec.Mode != "recovery" || rec.UIURL != "" {
			t.Fatalf("unexpected recovery info: %+v, %v", rec, err)
		}
	})
}

func TestStateTracesIgnoresLeadInfo(t *testing.T) {
	db := storetest.Open(t)
	ctx := t.Context()
	// Insert directly to simulate PostgreSQL leadership having written lead.info
	// before bootstrap initializes pki.ca.
	raw := []byte(`{"hostname":"rh1","mode":"normal"}`)
	if err := db.SeedLeadKVForTest(ctx, store.LeadInfoKey, raw); err != nil {
		t.Fatal(err)
	}
	traces, err := db.StateTraces(ctx)
	if err != nil || len(traces) != 0 {
		t.Fatalf("StateTraces(lead.info only) = (%v, %v), want empty", traces, err)
	}
}

func TestLeadInfoLifecyclePostgres(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	ctx := t.Context()
	ctrl := pgCtrl(t, dsn)
	a, b := openPG(t, dsn), openPG(t, dsn)
	alone := func() { t.Error("unexpected standby") }

	if _, ok, err := b.LeadInfo(ctx); err != nil || ok {
		t.Fatalf("initial LeadInfo = (%v, %v), want false/nil", ok, err)
	}
	if a.Set(ctx, store.LeadInfoKey, []byte("{}")) == nil || a.Set(ctx, store.LeadInfoKey, nil) == nil {
		t.Fatal("Set allowed reserved lead.info")
	}

	// Leader A writes fresh metadata atomically with lead.token.
	since := time.Now().UTC().Truncate(time.Second)
	_, releaseA, err := a.LeadWithInfo(ctx, func() api.LeaderInfo {
		return api.LeaderInfo{
			Hostname: "rh1",
			APIURL:   "https://rh1.example.com:7443",
			UIURL:    "https://rh1.example.com",
			Mode:     "normal",
			Since:    since,
		}
	}, alone)
	check(t, err)

	info, ok, err := b.LeadInfo(ctx)
	check(t, err)
	if !ok || info.Stale || info.Hostname != "rh1" || info.APIURL != "https://rh1.example.com:7443" || info.UIURL != "https://rh1.example.com" || info.Mode != "normal" {
		t.Fatalf("fresh LeadInfo = (%+v, %v)", info, ok)
	}

	// Simulate an older server overwriting lead.token without touching lead.info.
	_, err = ctrl.Exec(ctx, "UPDATE kv SET value = $2 WHERE id = $1", store.LeadTokenKey, []byte("older-token"))
	check(t, err)
	info, ok, err = b.LeadInfo(ctx)
	check(t, err)
	if !ok || !info.Stale || info.Hostname != "rh1" {
		t.Fatalf("stale LeadInfo after older takeover = (%+v, %v)", info, ok)
	}

	// Clean release after losing leadership does not wipe a newer leader's row.
	releaseA()
	if _, ok, err := b.LeadInfo(ctx); err != nil || !ok {
		t.Fatalf("release after lost leadership unexpectedly deleted lead.info: (%v, %v)", ok, err)
	}

	// Takeover via Lead() without info clears stale lead.info.
	_, releaseB, err := b.Lead(ctx, alone)
	check(t, err)
	if _, ok, err := a.LeadInfo(ctx); err != nil || ok {
		t.Fatalf("Lead() without info left stale lead.info: (%v, %v)", ok, err)
	}
	releaseB()

	// Normal clean release removes lead.info cleanly.
	_, releaseA2, err := a.LeadWithInfo(ctx, func() api.LeaderInfo { return api.LeaderInfo{Hostname: "rh1", Mode: "normal"} }, alone)
	check(t, err)
	if info, ok, err := b.LeadInfo(ctx); err != nil || !ok || info.Stale || info.Hostname != "rh1" {
		t.Fatalf("LeadInfo after re-acquire = (%+v, %v, %v)", info, ok, err)
	}
	releaseA2()
	if _, ok, err := b.LeadInfo(ctx); err != nil || ok {
		t.Fatalf("LeadInfo after clean release = (%v, %v), want false/nil", ok, err)
	}
}
