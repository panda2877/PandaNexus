package guard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// statefulEmby 是支持读写的假 Emby（模拟三个写接口的契约）。
type statefulEmby struct {
	libs     []map[string]any
	guids    []string
	cfg      map[string]any
	policy   map[string]any
	userID   string
	posts    []string
	policyOK bool
}

func (s *statefulEmby) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/Library/VirtualFolders", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(s.libs)
	})
	mux.HandleFunc("/Library/VirtualFolders/LibraryOptions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusOK)
			return
		}
		var body struct {
			Id             string         `json:"Id"`
			LibraryOptions map[string]any `json:"LibraryOptions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.posts = append(s.posts, "library:"+body.Id)
		for i := range s.libs {
			if s.guids[i] == body.Id {
				s.libs[i]["LibraryOptions"] = body.LibraryOptions
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/System/Configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(s.cfg)
	})
	mux.HandleFunc("/System/Configuration/Partial", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.posts = append(s.posts, "system")
		for k, v := range body {
			s.cfg[k] = v
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/Users", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"Name": "panda", "Id": s.userID, "Policy": s.policy}})
	})
	mux.HandleFunc("/Users/"+s.userID+"/Policy", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusOK)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.posts = append(s.posts, "policy")
		if _, has := body["AuthenticationProviderId"]; has {
			s.policyOK = false
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.policy = body
		s.policyOK = true
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func newStatefulEmby(t *testing.T) (*statefulEmby, *httptest.Server) {
	t.Helper()
	st := &statefulEmby{
		guids:  []string{"guid-1"},
		userID: "user-1",
		libs: []map[string]any{{
			"Name": "电影", "ItemId": "3", "Id": "3", "Guid": "guid-1",
			"LibraryOptions": map[string]any{
				"EnableRealtimeMonitor": true,
				"SaveLocalMetadata":     false,
				"EnablePhotos":          true,
				"MetadataSavers":        []any{},
			},
		}},
		cfg: map[string]any{
			"EnableExternalContentInSuggestions": true,
			"EnableSavedMetadataForPeople":       false,
		},
		policy: map[string]any{
			"EnableSubtitleDownloading":      true,
			"EnableVideoPlaybackTranscoding": true,
			"EnableAudioPlaybackTranscoding": true,
			"EnablePlaybackRemuxing":         true,
			"EnableSyncTranscoding":          true,
			"EnableMediaConversion":          true,
			"AuthenticationProviderId":       "Emby.Server.Implementations.Library.DefaultAuthenticationProvider",
		},
	}
	srv := httptest.NewServer(st.handler())
	t.Cleanup(srv.Close)
	return st, srv
}

func TestPlanFixesCoversViolations(t *testing.T) {
	_, srv := newStatefulEmby(t)
	insp := NewEmbyInspector(srv.URL, "key", 0)
	fixes, err := PlanFixes(context.Background(), insp, false)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]bool{}
	for _, f := range fixes {
		fields[f.Scope+"."+f.Field] = true
	}
	for _, want := range []string{
		"library.EnableRealtimeMonitor",
		"library.EnablePhotos",
		"system.EnableExternalContentInSuggestions",
		"policy.EnableSubtitleDownloading",
	} {
		if !fields[want] {
			t.Errorf("修复计划缺少 %s：%+v", want, fixes)
		}
	}
	// 默认不动转码开关
	for _, f := range fixes {
		if strings.Contains(f.Field, "Transcoding") || f.Field == "EnablePlaybackRemuxing" || f.Field == "EnableSyncTranscoding" || f.Field == "EnableMediaConversion" {
			t.Errorf("默认不应包含转码类开关：%s", f.Field)
		}
	}
	// withTranscode=true 时才纳入
	fixes2, _ := PlanFixes(context.Background(), insp, true)
	found := false
	for _, f := range fixes2 {
		if f.Field == "EnableVideoPlaybackTranscoding" {
			found = true
		}
	}
	if !found {
		t.Errorf("withTranscode 应包含转码开关")
	}
}

type memAudit struct{ rows []string }

func (m *memAudit) Write(_ context.Context, operator, switchName, oldVal, newVal, reason string) error {
	m.rows = append(m.rows, operator+"|"+switchName+"|"+oldVal+"|"+newVal+"|"+reason)
	return nil
}

// TestTypeOptionsFetchersAreCleared 回归：TypeOptions 里勾了下载器（真正会外网刮）时，
// 修复计划要给出 TypeOptions 并在回写后清空勾选。
func TestTypeOptionsFetchersAreCleared(t *testing.T) {
	st, srv := newStatefulEmby(t)
	st.libs[0]["LibraryOptions"].(map[string]any)["TypeOptions"] = []any{
		map[string]any{"Type": "Movie", "MetadataFetchers": []any{"tmdb"}, "ImageFetchers": []any{"tmdb"}},
	}
	insp := NewEmbyInspector(srv.URL, "key", 0)
	fixes, err := PlanFixes(context.Background(), insp, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range fixes {
		if f.Field == "TypeOptions" {
			found = true
		}
	}
	if !found {
		t.Fatalf("修复计划应包含 TypeOptions：%+v", fixes)
	}
	audit := &memAudit{}
	if _, err := ApplyFixes(context.Background(), insp, fixes, "ops", "BR-8 初始化", audit); err != nil {
		t.Fatal(err)
	}
	opts := st.libs[0]["LibraryOptions"].(map[string]any)
	list, _ := opts["TypeOptions"].([]any)
	if len(list) != 1 {
		t.Fatalf("TypeOptions 应仍存在一条：%v", opts["TypeOptions"])
	}
	m := list[0].(map[string]any)
	if listNonEmpty(m["MetadataFetchers"]) || listNonEmpty(m["ImageFetchers"]) {
		t.Errorf("下载器勾选应被清空：%v", m)
	}
}

func TestApplyFixesWritesAndAudits(t *testing.T) {
	st, srv := newStatefulEmby(t)
	insp := NewEmbyInspector(srv.URL, "key", 0)
	fixes, err := PlanFixes(context.Background(), insp, false)
	if err != nil {
		t.Fatal(err)
	}
	audit := &memAudit{}
	n, err := ApplyFixes(context.Background(), insp, fixes, "ops", "BR-8 初始化", audit)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(fixes) {
		t.Errorf("实际修改 %d 项，计划 %d 项", n, len(fixes))
	}
	if len(audit.rows) != len(fixes) {
		t.Errorf("审计行数 %d != 修改数 %d", len(audit.rows), len(fixes))
	}
	// 库选项确实被改
	opts := st.libs[0]["LibraryOptions"].(map[string]any)
	if opts["EnableRealtimeMonitor"] != false || opts["EnablePhotos"] != false {
		t.Errorf("库选项未改到位：%v", opts)
	}
	// 系统配置确实被改
	if st.cfg["EnableExternalContentInSuggestions"] != false {
		t.Errorf("系统配置未改到位：%v", st.cfg)
	}
	// 用户策略确实被改，且 AuthenticationProviderId 被剔除
	if st.policy["EnableSubtitleDownloading"] != false {
		t.Errorf("用户策略未改到位：%v", st.policy)
	}
	if _, has := st.policy["AuthenticationProviderId"]; has {
		t.Errorf("回写不应带 AuthenticationProviderId")
	}
	if !st.policyOK {
		t.Errorf("策略回写被 Emby 拒绝")
	}
}
