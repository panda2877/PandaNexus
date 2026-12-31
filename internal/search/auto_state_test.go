package search

import (
	"context"
	"path/filepath"
	"testing"

	"pandanexus/internal/store"
)

func TestNewPreservesDBDisabledAndFailedSince(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s := stUpsertSrc(t, st, ctx, "persist-test")

	// 手动停用后，重建聚合器（模拟重启）不得把 enabled 冲回 true
	if err := st.SetSourceEnabled(ctx, s.Name, false); err != nil {
		t.Fatal(err)
	}
	agg := New(st, []Source{&fakeSource{meta: SourceMeta{Name: s.Name, Kind: "site", Enabled: true}}}, Config{})
	if agg.sourceEnabled(s.Name, true) {
		t.Fatalf("aggregator re-enabled a DB-disabled source after restart")
	}
	row, err := st.GetSource(ctx, s.Name)
	if err != nil || row.Enabled {
		t.Fatalf("DB enabled got overwritten by New: %+v err=%v", row, err)
	}

	// failed_since：连续失败起点固定，成功一次清空
	r1, err := st.RecordSourceCall(ctx, s.Name, false, 0, "boom1", 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	row1, _ := st.GetSource(ctx, s.Name)
	if row1.FailedSince == "" || r1.FailCount != 1 {
		t.Fatalf("expected failed_since set: %+v", row1)
	}
	_, _ = st.RecordSourceCall(ctx, s.Name, false, 0, "boom2", 3, 3)
	row2, _ := st.GetSource(ctx, s.Name)
	if row2.FailedSince != row1.FailedSince {
		t.Fatalf("failed_since should stay fixed on continuous failure: %s -> %s", row1.FailedSince, row2.FailedSince)
	}
	_, _ = st.RecordSourceCall(ctx, s.Name, true, 1, "", 3, 3)
	row3, _ := st.GetSource(ctx, s.Name)
	if row3.FailedSince != "" || row3.FailCount != 0 {
		t.Fatalf("failed_since should clear on success: %+v", row3)
	}
}

func stUpsertSrc(t *testing.T, st *store.Store, ctx context.Context, name string) store.Source {
	t.Helper()
	row := store.Source{Name: name, Kind: "site", Enabled: true, Status: "ok"}
	if err := st.UpsertSource(ctx, row); err != nil {
		t.Fatal(err)
	}
	return row
}
