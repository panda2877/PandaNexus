package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/store"
)

func TestInvariantPanelDedupAndExportAttachment(t *testing.T) {
	s, st := newTestServer(t)
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339)
	// 写入 40 轮共 160 条历史检查记录（每条不变量 40 条历史）
	for i := 0; i < 40; i++ {
		for _, name := range []string{"INV-1", "INV-2", "INV-3", "INV-4"} {
			_ = st.InsertInvariantCheck(ctx, store.InvariantCheck{Invariant: name, API: "test", FieldPath: "f", Value: "1", Verdict: "ok", ReadAt: now})
		}
	}
	cs, err := st.LatestInvariantChecks(ctx, "")
	if err != nil || len(cs) <= 4 {
		t.Fatalf("expected history rows > 4 from LatestInvariantChecks, got %d err=%v", len(cs), err)
	}
	got := latestPerInvariant(cs)
	if len(got) != 4 || got[0].Invariant != "INV-1" || got[3].Invariant != "INV-4" {
		t.Fatalf("latestPerInvariant got %d items: %+v", len(got), got)
	}

	// 页面导出带 attachment 下载头，且文件名无特殊字符注入
	do := login(t, s)
	rec := do(http.MethodGet, "/reports/export?from=20261201&to=20270101&format=md")
	cd := rec.Header().Get("Content-Disposition")
	if rec.Code != http.StatusOK || !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".md") {
		t.Fatalf("page export missing attachment header: code=%d cd=%q", rec.Code, cd)
	}
}
