package store

import (
	"testing"
)

func TestUpstreamNoticeAdoptIdempotent(t *testing.T) {
	st, ctx := newTestStore(t)

	ok, err := st.InsertUpstreamNotice(ctx, UpstreamNotice{
		Repo: "wu529778790/panhub.shenzjd.com", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Kind: "added", Plugin: "ouge2", Title: "新增插件 ouge2",
	})
	if err != nil || !ok {
		t.Fatalf("insert ok=%v err=%v", ok, err)
	}
	// 同 sha+plugin 重复写入幂等。
	ok, err = st.InsertUpstreamNotice(ctx, UpstreamNotice{
		Repo: "wu529778790/panhub.shenzjd.com", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Kind: "added", Plugin: "ouge2", Title: "新增插件 ouge2",
	})
	if err != nil || ok {
		t.Fatalf("re-insert ok=%v err=%v want false", ok, err)
	}
	items, err := st.ListUpstreamNotices(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("notices=%d err=%v", len(items), err)
	}
	id := items[0].ID
	if items[0].Adopted {
		t.Fatalf("new notice should not be adopted: %+v", items[0])
	}

	// 首次采纳：changed=true，字段落库。
	changed, err := st.MarkUpstreamNoticeAdopted(ctx, id, "ouge2", "ouge", "http://127.0.0.1:9")
	if err != nil || !changed {
		t.Fatalf("first mark changed=%v err=%v", changed, err)
	}
	row, err := st.GetUpstreamNotice(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !row.Adopted || row.AdoptedName != "ouge2" || row.AdoptedKind != "ouge" ||
		row.AdoptedURL != "http://127.0.0.1:9" || row.AdoptedAt == "" {
		t.Fatalf("adopted row=%+v", row)
	}

	// 重复采纳：changed=false 且字段不被改写（幂等）。
	changed, err = st.MarkUpstreamNoticeAdopted(ctx, id, "other", "panhub", "http://example.com")
	if err != nil || changed {
		t.Fatalf("second mark changed=%v err=%v want false", changed, err)
	}
	row2, err := st.GetUpstreamNotice(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row2.AdoptedName != "ouge2" || row2.AdoptedKind != "ouge" || row2.AdoptedURL != "http://127.0.0.1:9" || row2.AdoptedAt != row.AdoptedAt {
		t.Fatalf("second mark mutated adopted row: %+v", row2)
	}

	// 不存在的提示：changed=false 且无错误。
	changed, err = st.MarkUpstreamNoticeAdopted(ctx, 99999, "x", "panhub", "")
	if err != nil || changed {
		t.Fatalf("missing notice mark changed=%v err=%v", changed, err)
	}

	adopted, err := st.ListAdoptedUpstreamSources(ctx)
	if err != nil || len(adopted) != 1 || adopted[0].ID != id {
		t.Fatalf("adopted sources=%+v err=%v", adopted, err)
	}
}
