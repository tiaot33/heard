package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHotwordsCRUDDeduplicationOrderingAndIdempotency(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "hotwords.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	var tbl string
	if err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='hotwords'`).Scan(&tbl); err != nil {
		t.Fatalf("expected hotwords table: %v", err)
	}

	got, err := store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 hotwords initially, got %v", got)
	}

	t1 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	added, items, err := store.AddHotwords(ctx, []string{"  OceanBase ", "TiDB", "TiDB", "飞书文档"}, t1)
	if err != nil {
		t.Fatalf("AddHotwords batch 1: %v", err)
	}
	if added != 3 || len(items) != 3 {
		t.Fatalf("added=%d len(items)=%d, want 3, 3", added, len(items))
	}

	t2 := t1.Add(time.Second)
	added, items, err = store.AddHotwords(ctx, []string{"TiDB", "Deepgram", "Anker"}, t2)
	if err != nil {
		t.Fatalf("AddHotwords batch 2: %v", err)
	}
	if added != 2 || len(items) != 5 {
		t.Fatalf("added=%d len(items)=%d, want 2, 5", added, len(items))
	}

	added, items, err = store.AddHotwords(ctx, []string{"TiDB", "Anker"}, t2.Add(time.Second))
	if err != nil {
		t.Fatalf("AddHotwords idempotent retry: %v", err)
	}
	if added != 0 || len(items) != 5 {
		t.Fatalf("idempotent retry added=%d len(items)=%d, want 0, 5", added, len(items))
	}

	// Newest-first ordering: created_at DESC, rowid DESC.
	wantTerms := []string{"Anker", "Deepgram", "飞书文档", "TiDB", "OceanBase"}
	for i, want := range wantTerms {
		if items[i].Term != want {
			t.Errorf("items[%d].Term = %q, want %q", i, items[i].Term, want)
		}
	}

	got, err = store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords: %v", err)
	}
	if len(got) != len(wantTerms) {
		t.Fatalf("len(hotwords) = %d, want %d (%+v)", len(got), len(wantTerms), got)
	}
	for i, want := range wantTerms {
		if got[i].Term != want {
			t.Errorf("hotwords[%d].Term = %q, want %q", i, got[i].Term, want)
		}
	}

	deleted, items, err := store.DeleteHotwords(ctx, []string{"  TiDB  ", "TiDB", "NonExistent"})
	if err != nil {
		t.Fatalf("DeleteHotwords: %v", err)
	}
	if deleted != 1 || len(items) != 4 {
		t.Fatalf("deleted=%d len(items)=%d, want 1, 4", deleted, len(items))
	}

	deleted, items, err = store.DeleteHotwords(ctx, []string{"TiDB"})
	if err != nil {
		t.Fatalf("DeleteHotwords idempotent retry: %v", err)
	}
	if deleted != 0 || len(items) != 4 {
		t.Fatalf("second delete=%d len(items)=%d, want 0, 4", deleted, len(items))
	}

	got, err = store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords after delete: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(hotwords) after delete = %d, want 4", len(got))
	}
}

func TestHotwordsValidationAndLimits(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "limits.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)

	invalidCases := []struct {
		name  string
		terms []string
	}{
		{"empty_after_trim", []string{"   \t  "}},
		{"mixed_with_empty", []string{"ValidTerm", ""}},
		{"newline_control", []string{"hello\nworld"}},
		{"tab_control", []string{"hello\tworld"}},
		{"nul_control", []string{"hello\x00world"}},
		{"invalid_utf8", []string{string([]byte{0xff, 0xfe})}},
		{"exceeds_64_runes_ascii", []string{strings.Repeat("a", MaxHotwordRunes+1)}},
		{"exceeds_64_runes_cjk", []string{strings.Repeat("字", MaxHotwordRunes+1)}},
	}
	for _, tc := range invalidCases {
		t.Run("add_"+tc.name, func(t *testing.T) {
			if _, _, err := store.AddHotwords(ctx, tc.terms, now); err == nil {
				t.Fatalf("expected validation error for AddHotwords %s", tc.name)
			} else if _, ok := errors.AsType[*ValidationError](err); !ok {
				t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
			}
		})
		t.Run("delete_"+tc.name, func(t *testing.T) {
			if _, _, err := store.DeleteHotwords(ctx, tc.terms); err == nil {
				t.Fatalf("expected validation error for DeleteHotwords %s", tc.name)
			} else if _, ok := errors.AsType[*ValidationError](err); !ok {
				t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
			}
		})
	}

	exact64 := strings.Repeat("热", MaxHotwordRunes)
	if added, items, err := store.AddHotwords(ctx, []string{exact64}, now); err != nil || added != 1 || len(items) != 1 {
		t.Fatalf("exact 64-rune term failed: added=%d len=%d err=%v", added, len(items), err)
	}

	batch := make([]string, 0, MaxHotwordsCount-1)
	for i := range MaxHotwordsCount - 1 {
		batch = append(batch, fmt.Sprintf("热词-%03d", i))
	}
	if added, items, err := store.AddHotwords(ctx, batch, now.Add(time.Second)); err != nil || added != MaxHotwordsCount-1 || len(items) != MaxHotwordsCount {
		t.Fatalf("fill to 500 failed: added=%d len=%d err=%v", added, len(items), err)
	}

	if added, items, err := store.AddHotwords(ctx, []string{exact64, "热词-000"}, now.Add(2*time.Second)); err != nil || added != 0 || len(items) != MaxHotwordsCount {
		t.Fatalf("re-adding existing terms at capacity failed: added=%d len=%d err=%v", added, len(items), err)
	}

	if _, _, err := store.AddHotwords(ctx, []string{"overflow-501"}, now.Add(3*time.Second)); err == nil {
		t.Fatal("expected error when exceeding 500 hotwords")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError on 501st hotword, got %T (%v)", err, err)
	}

	got, err := store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords after overflow rollback: %v", err)
	}
	if len(got) != MaxHotwordsCount {
		t.Fatalf("count after rollback = %d, want %d", len(got), MaxHotwordsCount)
	}
}

func TestManageHotwordsCombinedBoundaryAndRollback(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manage-hotwords.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t1 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	added, deleted, items, err := store.ManageHotwords(ctx, nil, nil, t1)
	if err != nil || added != 0 || deleted != 0 || len(items) != 0 {
		t.Fatalf("view-only empty = (%d, %d, len=%d, err=%v), want (0, 0, 0, nil)", added, deleted, len(items), err)
	}

	added, deleted, items, err = store.ManageHotwords(ctx, []string{"  OceanBase ", "TiDB", "TiDB"}, nil, t1)
	if err != nil || added != 2 || deleted != 0 || len(items) != 2 {
		t.Fatalf("add-only = (%d, %d, len=%d, err=%v), want (2, 0, 2, nil)", added, deleted, len(items), err)
	}

	added, deleted, items, err = store.ManageHotwords(ctx, nil, []string{" TiDB ", "Missing"}, t1.Add(time.Second))
	if err != nil || added != 0 || deleted != 1 || len(items) != 1 || items[0].Term != "OceanBase" {
		t.Fatalf("delete-only = (%d, %d, %+v, err=%v)", added, deleted, items, err)
	}

	added, deleted, items, err = store.ManageHotwords(ctx, []string{"Deepgram", "Anker"}, []string{"OceanBase"}, t1.Add(2*time.Second))
	if err != nil || added != 2 || deleted != 1 || len(items) != 2 {
		t.Fatalf("combined delete+add = (%d, %d, %+v, err=%v)", added, deleted, items, err)
	}

	if _, _, _, err := store.ManageHotwords(ctx, []string{"ValidNew"}, []string{"   "}, t1.Add(3*time.Second)); err == nil {
		t.Fatal("expected validation error for empty delete term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	if _, _, _, err := store.ManageHotwords(ctx, []string{"bad\nterm"}, []string{"Anker"}, t1.Add(3*time.Second)); err == nil {
		t.Fatal("expected validation error for invalid add term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	got, err := store.ListHotwords(ctx)
	if err != nil || len(got) != 2 {
		t.Fatalf("invalid inputs must not mutate hotwords: len=%d err=%v", len(got), err)
	}

	fill := make([]string, 0, MaxHotwordsCount-2)
	for i := range MaxHotwordsCount - 2 {
		fill = append(fill, fmt.Sprintf("fill-%03d", i))
	}
	if added, _, items, err = store.ManageHotwords(ctx, fill, nil, t1.Add(4*time.Second)); err != nil || added != MaxHotwordsCount-2 || len(items) != MaxHotwordsCount {
		t.Fatalf("fill to max = (added=%d, len=%d, err=%v)", added, len(items), err)
	}

	added, deleted, items, err = store.ManageHotwords(ctx, []string{"replacement-term"}, []string{"Anker"}, t1.Add(5*time.Second))
	if err != nil || added != 1 || deleted != 1 || len(items) != MaxHotwordsCount {
		t.Fatalf("swap at MaxHotwordsCount = (%d, %d, len=%d, err=%v), want (1, 1, %d, nil)", added, deleted, len(items), err, MaxHotwordsCount)
	}

	if _, _, _, err := store.ManageHotwords(ctx, []string{"overflow-a", "overflow-b"}, []string{"Deepgram"}, t1.Add(6*time.Second)); err == nil {
		t.Fatal("expected overflow error when deleting 1 and adding 2 at MaxHotwordsCount")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError on overflow, got %T (%v)", err, err)
	}

	got, err = store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords after combined overflow rollback: %v", err)
	}
	if len(got) != MaxHotwordsCount {
		t.Fatalf("count after combined overflow rollback = %d, want %d", len(got), MaxHotwordsCount)
	}
	foundDeepgram := false
	for _, hw := range got {
		if hw.Term == "Deepgram" {
			foundDeepgram = true
			break
		}
	}
	if !foundDeepgram {
		t.Fatal("expected Deepgram delete to be rolled back on overflow")
	}
}

func BenchmarkListHotwords500(b *testing.B) {
	ctx := b.Context()
	store, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer store.Close()

	terms := make([]string, MaxHotwordsCount)
	for i := range MaxHotwordsCount {
		terms[i] = fmt.Sprintf("专有名词Term%03d", i)
	}
	if _, _, err := store.AddHotwords(ctx, terms, time.Now().UTC()); err != nil {
		b.Fatalf("seed 500 hotwords: %v", err)
	}

	for b.Loop() {
		items, err := store.ListHotwords(ctx)
		if err != nil {
			b.Fatalf("ListHotwords: %v", err)
		}
		if len(items) != MaxHotwordsCount {
			b.Fatalf("len = %d, want %d", len(items), MaxHotwordsCount)
		}
	}
}
