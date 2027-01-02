package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestEmbyTokenFromRequest(t *testing.T) {
	cases := []struct {
		name   string
		target string
		header map[string]string
		want   string
	}{
		{
			name:   "X-Emby-Token 优先",
			target: "/emby/Videos/7/stream?api_key=query-tok",
			header: map[string]string{"X-Emby-Token": "  header-tok  ", "Authorization": `MediaBrowser Token="auth-tok"`},
			want:   "header-tok",
		},
		{
			name:   "Authorization MediaBrowser Token 带引号",
			target: "/emby/Videos/7/stream?api_key=query-tok",
			header: map[string]string{"Authorization": `MediaBrowser Client="Infuse", Token="  auth-tok  "`},
			want:   "auth-tok",
		},
		{
			name:   "Authorization 小写 token 无引号",
			target: "/emby/Videos/7/stream",
			header: map[string]string{"Authorization": "mediabrowser token=raw-tok-123"},
			want:   "raw-tok-123",
		},
		{
			name:   "Authorization 单引号 token",
			target: "/emby/Videos/7/stream",
			header: map[string]string{"Authorization": "MediaBrowser Token='sq-tok'"},
			want:   "sq-tok",
		},
		{
			name:   "api_key query 兜底",
			target: "/emby/Videos/7/stream?api_key=%20query-tok%20",
			header: map[string]string{"Authorization": "MediaBrowser Token=\"\""},
			want:   "query-tok",
		},
		{
			name:   "全空或纯空格返回空",
			target: "/emby/Videos/7/stream?api_key=%20%20",
			header: map[string]string{"X-Emby-Token": "   ", "Authorization": "MediaBrowser Token=\"  \""},
			want:   "",
		},
		{
			name:   "非 MediaBrowser Authorization 不解析",
			target: "/emby/Videos/7/stream",
			header: map[string]string{"Authorization": `Bearer Token="bearer-tok"`},
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.target, nil)
			for k, v := range tc.header {
				r.Header.Set(k, v)
			}
			if got := embyTokenFromRequest(r); got != tc.want {
				t.Fatalf("embyTokenFromRequest=%q want %q", got, tc.want)
			}
		})
	}
}

// fakeEmbyUpstream 模拟 Emby 4.10.3 的最小行为契约：
//   - /Items?Ids=...&Fields=Path：校验 X-Emby-Token（在 validTokens 集合内才 200，否则 401），
//     按 token→(itemID→Path) 的可见范围返回 Items；
//   - 其它路径（如 /Videos/{id}/stream）：记录透传请求，按 token 是否有效返回 200 或 401（绝不 302）。
type fakeEmbyUpstream struct {
	mu             sync.Mutex
	visible        map[string]map[string]string // token -> itemID -> Path
	itemAPICalls   int
	lastItemsRawQ  string
	lastItemsToken string
	streamHits     []string // "path?query|token"
}

func (f *fakeEmbyUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get("X-Emby-Token"))
		if token == "" {
			token = strings.TrimSpace(r.URL.Query().Get("api_key"))
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		_, tokenValid := f.visible[token]

		if r.URL.Path == "/Items" {
			f.itemAPICalls++
			f.lastItemsRawQ = r.URL.RawQuery
			f.lastItemsToken = r.Header.Get("X-Emby-Token")
			if !tokenValid {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
			ids := strings.Split(r.URL.Query().Get("Ids"), ",")
			type it struct {
				ID   string `json:"Id"`
				Path string `json:"Path"`
			}
			items := []it{}
			for _, id := range ids {
				if p, ok := f.visible[token][strings.TrimSpace(id)]; ok {
					items = append(items, it{ID: id, Path: p})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items})
			return
		}

		f.streamHits = append(f.streamHits, r.URL.RequestURI()+"|"+token)
		if !tokenValid {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"emby upstream unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("emby upstream ok"))
	})
}

func (f *fakeEmbyUpstream) snapshot() (itemCalls int, streamHits []string, lastRawQ, lastToken string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.itemAPICalls, append([]string(nil), f.streamHits...), f.lastItemsRawQ, f.lastItemsToken
}

func TestEmbyProxyDirectPlayAuth(t *testing.T) {
	const validA = "token-user-A-secret"
	const validB = "token-user-B-secret"
	const forged = "forged-token-999"

	// 先把 seeded item 的 rel 拿到再配 fake，因为 newPlayTestServer 每个实例独立。
	_, _, _, _, seededRel := newPlayTestServer(t)

	newEnv := func() (*Server, *fakeEmbyUpstream) {
		up := &fakeEmbyUpstream{visible: map[string]map[string]string{
			validA: {"7": "/media/" + seededRel},
			// token B 是有效用户，但 item 7 对它不可见（返回空 Items）
			validB: {},
		}}
		srv := httptest.NewServer(up.handler())
		t.Cleanup(srv.Close)

		s, _, _, _, _ := newPlayTestServer(t)
		s.cfg.Emby.BaseURL = srv.URL
		s.cfg.Emby.MediaMount = "/media"
		s.cfg.Emby.APIKey = "server-admin-api-key" // 拦截链路绝不能用管理员 Key 代替用户 token
		return s, up
	}

	t.Run("无token空token伪造token一律不302且透传上游401", func(t *testing.T) {
		cases := []struct {
			name       string
			target     string
			header     map[string]string
			wantItems  int
			wantStream bool
			wantToken  string
		}{
			{"完全无凭证", "/emby/Videos/7/stream?static=true", nil, 0, true, ""},
			{"空头与空query", "/emby/Videos/7/stream?static=true&api_key=", map[string]string{"X-Emby-Token": "   "}, 0, true, ""},
			{"纯空格api_key", "/emby/Videos/7/stream?static=true&api_key=%20%20", nil, 0, true, ""},
			{"伪造token上游401", "/emby/Videos/7/stream?static=true", map[string]string{"X-Emby-Token": forged}, 1, true, forged},
			{"伪造token走api_key", "/emby/Videos/7/stream?static=true&api_key=" + forged, nil, 1, true, forged},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s, up := newEnv()
				r := httptest.NewRequest(http.MethodGet, tc.target, nil)
				for k, v := range tc.header {
					r.Header.Set(k, v)
				}
				rec := httptest.NewRecorder()
				s.handleEmbyProxy(rec, r)

				if rec.Code == http.StatusFound || strings.Contains(rec.Header().Get("Location"), "/play/") {
					t.Fatalf("未授权请求绝不能 302 到 /play/，got code=%d Location=%q", rec.Code, rec.Header().Get("Location"))
				}
				itemCalls, streamHits, _, _ := up.snapshot()
				if itemCalls != tc.wantItems {
					t.Fatalf("上游 /Items 调用次数=%d want %d", itemCalls, tc.wantItems)
				}
				if len(streamHits) == 0 {
					t.Fatal("请求必须透传到 Emby 上游，但上游未收到拉流请求")
				}
				last := streamHits[len(streamHits)-1]
				if !strings.HasPrefix(last, "/Videos/7/stream?static=true") {
					t.Fatalf("透传路径不符: %q", last)
				}
				gotToken := last[strings.LastIndex(last, "|")+1:]
				if gotToken != tc.wantToken {
					t.Fatalf("上游收到的原始 token=%q want %q", gotToken, tc.wantToken)
				}
				// 伪造 token 上游对拉流返回 401，中枢必须如实透传 401（无凭证请求上游也返回 401）。
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("透传响应码=%d want %d（上游 401）", rec.Code, http.StatusUnauthorized)
				}
			})
		}
	})

	t.Run("有效token且条目在库内才302且token不进query", func(t *testing.T) {
		s, up := newEnv()
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true&api_key="+validA, nil)
		rec := httptest.NewRecorder()
		s.handleEmbyProxy(rec, r)

		if rec.Code != http.StatusFound {
			t.Fatalf("有效 token + 在库条目应 302，got code=%d body=%s", rec.Code, rec.Body.String())
		}
		loc := rec.Header().Get("Location")
		if !strings.HasSuffix(loc, "/play/pc-abc123") {
			t.Fatalf("Location=%q 应以 /play/pc-abc123 结尾", loc)
		}
		itemCalls, streamHits, rawQ, tok := up.snapshot()
		if itemCalls != 1 || len(streamHits) != 0 {
			t.Fatalf("命中拦截不应透传拉流：itemCalls=%d streamHits=%v", itemCalls, streamHits)
		}
		if tok != validA {
			t.Fatalf("上游 /Items 收到的 X-Emby-Token=%q want %q", tok, validA)
		}
		if strings.Contains(rawQ, "api_key") || strings.Contains(rawQ, validA) {
			t.Fatalf("token 不得出现在 /Items URL query 中，RawQuery=%q", rawQ)
		}
		if !strings.Contains(rawQ, "Ids=7") || !strings.Contains(rawQ, "Fields=Path") {
			t.Fatalf("/Items query 参数不符: %q", rawQ)
		}
	})

	t.Run("有效token但item不可见或非本库Path走负缓存且只查一次上游", func(t *testing.T) {
		variants := []struct {
			name     string
			token    string
			itemID   string
			pathInEm string
			seedPath string // 若非空则写入 fake 的 Path
		}{
			{"item不存在Items为空", validA, "999999", "", ""},
			{"Path不在media_mount下", validA, "77", "/other/movie/a.strm", ""},
			{"Path不是strm后缀", validA, "78", "/media/电影/某片.mp4", ""},
			{"对当前用户不可见", validB, "7", "", ""},
		}
		for _, tc := range variants {
			t.Run(tc.name, func(t *testing.T) {
				s, up := newEnv()
				if tc.seedPath != "" || strings.HasPrefix(tc.pathInEm, "/") {
					up.mu.Lock()
					up.visible[tc.token][tc.itemID] = tc.pathInEm
					up.mu.Unlock()
				}
				beforeItems, _, _, _ := up.snapshot()
				for i := 0; i < 5; i++ {
					r := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+tc.itemID+"/stream?static=true", nil)
					r.Header.Set("X-Emby-Token", tc.token)
					rec := httptest.NewRecorder()
					s.handleEmbyProxy(rec, r)
					if rec.Code == http.StatusFound || strings.Contains(rec.Header().Get("Location"), "/play/") {
						t.Fatalf("第 %d 次不应 302：Location=%q", i+1, rec.Header().Get("Location"))
					}
					if rec.Code != http.StatusOK {
						t.Fatalf("有效 token 透传上游应返回 200，got %d", rec.Code)
					}
				}
				afterItems, streamHits, _, _ := up.snapshot()
				if diff := afterItems - beforeItems; diff != 1 {
					t.Fatalf("负结果缓存未生效：5 次请求触发了 %d 次 /Items 调用，期望 1 次", diff)
				}
				if len(streamHits) != 5 {
					t.Fatalf("5 次未拦截请求都应透传上游，上游收到 %d 次", len(streamHits))
				}
			})
		}
	})

	t.Run("跨用户token缓存隔离", func(t *testing.T) {
		s, _ := newEnv()
		// token A 先验证 item 7 → 正缓存命中 302
		rA := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
		rA.Header.Set("X-Emby-Token", validA)
		recA := httptest.NewRecorder()
		s.handleEmbyProxy(recA, rA)
		if recA.Code != http.StatusFound {
			t.Fatalf("token A 应 302，got %d", recA.Code)
		}

		// token B（有效但对 item 7 不可见）再请求 item 7 → 绝不能命中 A 的正缓存
		rB := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
		rB.Header.Set("X-Emby-Token", validB)
		recB := httptest.NewRecorder()
		s.handleEmbyProxy(recB, rB)
		if recB.Code == http.StatusFound {
			t.Fatalf("token B 命中了 token A 的缓存，发生越权 302: %q", recB.Header().Get("Location"))
		}

		// 伪造 token C 再请求 item 7 → 同样不能命中
		rC := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
		rC.Header.Set("X-Emby-Token", forged)
		recC := httptest.NewRecorder()
		s.handleEmbyProxy(recC, rC)
		if recC.Code != http.StatusUnauthorized {
			t.Fatalf("伪造 token 应透传上游 401，got code=%d Location=%q", recC.Code, recC.Header().Get("Location"))
		}
	})

	t.Run("hasTranscodeHints非空带合法token也不拦截", func(t *testing.T) {
		s, up := newEnv()
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?VideoCodec=h264&MaxStreamingBitrate=8000000", nil)
		r.Header.Set("X-Emby-Token", validA)
		rec := httptest.NewRecorder()
		s.handleEmbyProxy(rec, r)
		if rec.Code != http.StatusOK || strings.Contains(rec.Header().Get("Location"), "/play/") {
			t.Fatalf("带转码参数不应拦截：code=%d Location=%q", rec.Code, rec.Header().Get("Location"))
		}
		itemCalls, _, _, _ := up.snapshot()
		if itemCalls != 0 {
			t.Fatalf("转码请求在参数筛选阶段就应放行，不应调 /Items（调了 %d 次）", itemCalls)
		}
	})

	t.Run("请求自身携带服务端APIKey按普通token校验", func(t *testing.T) {
		s, up := newEnv()
		up.mu.Lock()
		up.visible["server-admin-api-key"] = map[string]string{"7": "/media/" + seededRel}
		up.mu.Unlock()
		r := httptest.NewRequest(http.MethodGet, "/emby/Videos/7/stream?static=true", nil)
		r.Header.Set("X-Emby-Token", "server-admin-api-key")
		rec := httptest.NewRecorder()
		s.handleEmbyProxy(rec, r)
		if rec.Code != http.StatusFound {
			t.Fatalf("持有管理员 Key 作为 token 且上游认可时应按普通 token 放行，got %d", rec.Code)
		}
	})
}

func TestEmbyPickConcurrentInitRace(t *testing.T) {
	const validTok = "race-token"
	_, _, _, _, seededRel := newPlayTestServer(t)

	visibleItems := map[string]string{"1": "/media/" + seededRel}
	for i := 2; i <= 32; i++ {
		// 其它 item 指向不存在的 strm（不在本库），产生负结果，正/负缓存并发写入
		visibleItems[fmt.Sprint(i)] = fmt.Sprintf("/media/not-in-db-%d.strm", i)
	}
	up := &fakeEmbyUpstream{visible: map[string]map[string]string{validTok: visibleItems}}
	upSrv := httptest.NewServer(up.handler())
	defer upSrv.Close()

	s, _, _, _, _ := newPlayTestServer(t)
	s.cfg.Emby.BaseURL = upSrv.URL
	s.cfg.Emby.MediaMount = "/media"

	// 冷启动：强制清空缓存，让 32 个 goroutine 同时触发 map 惰性初始化
	s.embyMu.Lock()
	s.embyPick = nil
	s.embyMu.Unlock()

	var wg sync.WaitGroup
	for i := 1; i <= 32; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			target := fmt.Sprintf("/emby/Videos/%d/stream?static=true", id)
			r := httptest.NewRequest(http.MethodGet, target, nil)
			r.Header.Set("X-Emby-Token", validTok)
			rec := httptest.NewRecorder()
			s.handleEmbyProxy(rec, r)
			if id == 1 {
				if rec.Code != http.StatusFound {
					t.Errorf("item 1 应 302，got %d", rec.Code)
				}
			} else if rec.Code == http.StatusFound {
				t.Errorf("未入库 item %d 不应 302", id)
			}
		}(i)
	}
	wg.Wait()
}
