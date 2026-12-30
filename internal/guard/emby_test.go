package guard

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pandanexus/internal/store"
)

// fakeEmby 起一个假 Emby：字段取值按 2026-12-30 真机实测的形状构造。
func fakeEmby(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/Library/VirtualFolders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{
			"Name":"电影","CollectionType":"movies","Locations":["/media/电影"],
			"LibraryOptions":{
				"EnableRealtimeMonitor": true,
				"SaveLocalMetadata": false,
				"AutomaticRefreshIntervalDays": 0,
				"PlaceholderMetadataRefreshIntervalDays": 0,
				"EnablePhotos": true,
				"EnableChapterImageExtraction": false,
				"ExtractChapterImagesDuringLibraryScan": false,
				"DownloadImagesInAdvance": false,
				"MetadataSavers": [],
				"TypeOptions": [{"Type":"Movie","MetadataFetchers":["tmdb"],"ImageFetchers":["tmdb"]}]
			}}]`))
	})
	mux.HandleFunc("/System/Configuration", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"EnableExternalContentInSuggestions": true, "EnableSavedMetadataForPeople": false}`))
	})
	mux.HandleFunc("/Users", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"Name":"panda","Id":"u1","Policy":{
			"EnableSubtitleDownloading": true,
			"EnableVideoPlaybackTranscoding": true,
			"EnableAudioPlaybackTranscoding": false,
			"EnablePlaybackRemuxing": false,
			"EnableTranscodingQuality": true,
			"EnableSyncTranscoding": false,
			"EnableMediaConversion": false}}]`))
	})
	mux.HandleFunc("/System/Info/Public", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"27eb353a39c645a7931e577727156acd","ServerName":"test"}`))
	})
	mux.HandleFunc("/Sessions", func(w http.ResponseWriter, r *http.Request) {
		// 空闲会话（无 NowPlayingItem / TranscodingInfo 键）+ 中枢自身会话
		_, _ = w.Write([]byte(`[
			{"Id":"s1","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","PlayState":{"IsPaused":false},"PlaylistLength":1},
			{"Id":"s2","Client":"PandaNexus","PlayableMediaTypes":[],"PlayState":{"IsPaused":false}}
		]`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// sessionsEmby 起一个只关心 /Users 与 /Sessions 的假 Emby。
func sessionsEmby(t *testing.T, usersJSON string, sessionsHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/Users", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(usersJSON))
	})
	mux.HandleFunc("/Sessions", sessionsHandler)
	mux.HandleFunc("/Library/VirtualFolders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/System/Configuration", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("/System/Info/Public", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"sid-1"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

const cleanUsersJSON = `[{"Name":"panda","Id":"u1","Policy":{
	"EnableSubtitleDownloading":false,
	"EnableVideoPlaybackTranscoding":false,
	"EnableAudioPlaybackTranscoding":false,
	"EnablePlaybackRemuxing":false,
	"EnableTranscodingQuality":false,
	"EnableSyncTranscoding":false,
	"EnableMediaConversion":false}}]`

func findSignal(t *testing.T, sigs []Signal, field string) Signal {
	t.Helper()
	for _, s := range sigs {
		if strings.Contains(s.FieldPath, field) {
			return s
		}
	}
	t.Fatalf("没找到字段 %s 的信号，信号=%+v", field, sigs)
	return Signal{}
}

func TestEmbyInspectorScrapeSignals(t *testing.T) {
	srv := fakeEmby(t)
	insp := NewEmbyInspector(srv.URL, "key", 0)
	sigs, err := insp.ScrapeSignals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// TypeOptions 勾了下载器 → 破坏（INV-1 的决定性开关）
	if s := findSignal(t, sigs, "MetadataFetchers"); !s.Violated {
		t.Errorf("TypeOptions.MetadataFetchers 非空应判破坏：%+v", s)
	}
	if s := findSignal(t, sigs, "ImageFetchers"); !s.Violated {
		t.Errorf("TypeOptions.ImageFetchers 非空应判破坏：%+v", s)
	}
	// SaveLocalMetadata=false → 正常
	if s := findSignal(t, sigs, "SaveLocalMetadata"); s.Violated {
		t.Errorf("SaveLocalMetadata=false 不应判破坏：%+v", s)
	}
	// EnableRealtimeMonitor / EnablePhotos：只记录不判破坏（probe 文档口径）
	if s := findSignal(t, sigs, "EnableRealtimeMonitor"); s.Violated {
		t.Errorf("EnableRealtimeMonitor 只记录不判破坏：%+v", s)
	} else if s.Value != "true" {
		t.Errorf("EnableRealtimeMonitor 应留证取值：%+v", s)
	}
	if s := findSignal(t, sigs, "EnablePhotos"); s.Violated {
		t.Errorf("EnablePhotos 只记录不判破坏：%+v", s)
	}
	// 服务器级：EnableExternalContentInSuggestions=true → 破坏
	if s := findSignal(t, sigs, "EnableExternalContentInSuggestions"); !s.Violated {
		t.Errorf("EnableExternalContentInSuggestions=true 应判破坏：%+v", s)
	}
	// 用户策略：EnableSubtitleDownloading 只记录不判破坏
	if s := findSignal(t, sigs, "EnableSubtitleDownloading"); s.Violated {
		t.Errorf("EnableSubtitleDownloading 只记录不判破坏：%+v", s)
	}
}

func TestEmbyInspectorTranscodeSignals(t *testing.T) {
	srv := fakeEmby(t)
	insp := NewEmbyInspector(srv.URL, "key", 0)
	sigs, err := insp.TranscodeSignals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s := findSignal(t, sigs, "EnableVideoPlaybackTranscoding"); !s.Violated {
		t.Errorf("EnableVideoPlaybackTranscoding=true 应判破坏：%+v", s)
	}
	if s := findSignal(t, sigs, "EnableAudioPlaybackTranscoding"); s.Violated {
		t.Errorf("EnableAudioPlaybackTranscoding=false 不应判破坏：%+v", s)
	}
	if s := findSignal(t, sigs, "EnableTranscodingQuality"); !s.Violated {
		t.Errorf("EnableTranscodingQuality=true 应判破坏：%+v", s)
	}
}

func TestEmbyInspectorTranscodeSignalsRuntimeTranscodingViolated(t *testing.T) {
	sessions := `[
		{"Id":"s-idle","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","PlayState":{"IsPaused":false},"PlaylistLength":1},
		{"Id":"s-play","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","DeviceName":"Mac",
		 "NowPlayingItem":{"Id":"7","Name":"扬名立万","Type":"Movie"},
		 "PlayState":{"PositionTicks":123456,"PlayMethod":"Transcode"},
		 "TranscodingInfo":{"VideoCodec":"h264","AudioCodec":"aac","Container":"mp4","IsVideoDirect":false,"IsAudioDirect":false,
			"TranscodeReasons":["VideoCodecNotSupported"],"Bitrate":4000000,"CompletionPercentage":12.5}},
		{"Id":"s-self","Client":"PandaNexus","UserId":"","PlayableMediaTypes":[],"PlayState":{"IsPaused":false}}
	]`
	srv := sessionsEmby(t, cleanUsersJSON, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sessions))
	})
	insp := NewEmbyInspector(srv.URL, "key", 0)
	sigs, err := insp.TranscodeSignals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sg := findSignal(t, sigs, "Sessions")
	if !sg.Violated {
		t.Errorf("运行期存在 TranscodingInfo 应判破坏：%+v", sg)
	}
	for _, want := range []string{"VideoCodec=h264", "AudioCodec=aac", "TranscodeReasons", "Client=SenPlayer"} {
		if !strings.Contains(sg.Note, want) {
			t.Errorf("Note 应点明字段与取值 %q：%q", want, sg.Note)
		}
	}
	if strings.Contains(sg.Value+sg.Note+sg.FieldPath, "112.97.87.118") {
		t.Errorf("RemoteEndPoint 不得明文落库/日志：%+v", sg)
	}
}

func TestEmbyInspectorTranscodeSignalsIdleSessionsOK(t *testing.T) {
	// 只有空闲会话（无 NowPlayingItem / TranscodingInfo 键）→ 判 ok；中枢自身会话即使带 TranscodingInfo 也过滤。
	sessions := `[
		{"Id":"s-idle","UserId":"u1","UserName":"panda","Client":"SenPlayer","RemoteEndPoint":"112.97.87.118","PlayState":{"IsPaused":false},"PlaylistLength":1},
		{"Id":"s-self","Client":"PandaNexus","PlayableMediaTypes":[],"PlayState":{"IsPaused":false}},
		{"Id":"s-self2","Client":"PandaNexus","UserId":"u1","TranscodingInfo":{"VideoCodec":"h264","AudioCodec":"aac","TranscodeReasons":["VideoCodecNotSupported"]}}
	]`
	srv := sessionsEmby(t, cleanUsersJSON, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sessions))
	})
	insp := NewEmbyInspector(srv.URL, "key", 0)
	sigs, err := insp.TranscodeSignals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sg := findSignal(t, sigs, "Sessions")
	if sg.Violated {
		t.Errorf("只有空闲会话不应判破坏：%+v", sg)
	}
	if sg.Value != "none" {
		t.Errorf("空闲会话应留可观测读数 Value=none：%+v", sg)
	}
	if sg.Err != nil {
		t.Errorf("空闲会话不是读不到：%+v", sg)
	}
}

func TestEmbyInspectorTranscodeSignalsSessionsNoSignal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		st := status
		srv := sessionsEmby(t, cleanUsersJSON, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "fail", st)
		})
		insp := NewEmbyInspector(srv.URL, "key", 0)
		sigs, err := insp.TranscodeSignals(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		sg := findSignal(t, sigs, "Sessions")
		if sg.Err == nil {
			t.Errorf("HTTP %d 应产出 Err 信号（无信号源）：%+v", st, sg)
		}
		if sg.Violated {
			t.Errorf("读不到不得判破坏：%+v", sg)
		}
	}
}

func TestGuardCheckSessionsFailureIsNoSignal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		st := status
		ctx := context.Background()
		dir := t.TempDir()
		db, err := store.Open(filepath.Join(dir, "t.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		srv := sessionsEmby(t, cleanUsersJSON, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "fail", st)
		})
		insp := NewEmbyInspector(srv.URL, "key", 0)
		insp.ProxyClient = srv.Client()
		insp.ProxyProbeURL = srv.URL + "/System/Info/Public"
		svc := NewService(db, insp, nil, srv.URL, srv.URL)
		rep, err := svc.Check(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Verdicts[INV2] != VerdictNoSignal {
			t.Errorf("HTTP %d 时 INV2 应判 no_signal（不得当 ok），得到 %s", st, rep.Verdicts[INV2])
		}
		checks, _ := db.LatestInvariantChecks(ctx, INV2)
		sawSessionsErr := false
		for _, c := range checks {
			if c.FieldPath == "Sessions" && c.Verdict == VerdictNoSignal && c.Detail != "" {
				sawSessionsErr = true
			}
		}
		if !sawSessionsErr {
			t.Errorf("HTTP %d 应把 Sessions 无信号源留证写入 invariant_check：%+v", st, checks)
		}
		db.Close()
	}
}

func TestEmbyInspectorServerID(t *testing.T) {
	srv := fakeEmby(t)
	insp := NewEmbyInspector(srv.URL, "key", 0)
	sg, err := insp.ServerID(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if sg.Value != "27eb353a39c645a7931e577727156acd" {
		t.Errorf("ServerId = %q", sg.Value)
	}
}

func TestEmbyInspectorProxyReachable(t *testing.T) {
	// 未配置代理 → 判破坏（刮削无法出网）
	insp := NewEmbyInspector("http://127.0.0.1:1", "key", 0)
	sg, _ := insp.ProxyReachable(context.Background())
	if !sg.Violated {
		t.Errorf("未配置代理应判破坏：%+v", sg)
	}

	// 代理不可达（端口没人听）→ 判破坏
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	insp2 := NewEmbyInspector("http://127.0.0.1:1", "key", 0)
	insp2.ProxyClient = &http.Client{Timeout: 2 * time.Second}
	insp2.ProxyProbeURL = deadURL + "/configuration"
	sg2, _ := insp2.ProxyReachable(context.Background())
	if !sg2.Violated {
		t.Errorf("代理不可达应判破坏：%+v", sg2)
	}

	// 可达 → 不判破坏
	ok := fakeEmby(t)
	insp3 := NewEmbyInspector("http://127.0.0.1:1", "key", 0)
	insp3.ProxyClient = ok.Client()
	insp3.ProxyProbeURL = ok.URL + "/System/Info/Public"
	sg3, _ := insp3.ProxyReachable(context.Background())
	if sg3.Violated {
		t.Errorf("可达不应判破坏：%+v", sg3)
	}
}

func TestGuardCheckRecordsAndAlerts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	srv := fakeEmby(t)
	insp := NewEmbyInspector(srv.URL, "key", 0)
	// INV-3 用一个能通的服务（假 Emby 也能当探测目标）
	insp.ProxyClient = srv.Client()
	insp.ProxyProbeURL = srv.URL + "/System/Info/Public"

	// 入口与原始实例同址（生产里入口是网关的 /emby 前缀）→ ServerId 一致 → INV-4 ok
	svc := NewService(st, insp, nil, srv.URL, srv.URL)
	rep, err := svc.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdicts[INV1] != VerdictViolated {
		t.Errorf("INV1 判定 = %s, want violated", rep.Verdicts[INV1])
	}
	if rep.Verdicts[INV2] != VerdictViolated {
		t.Errorf("INV2 判定 = %s, want violated", rep.Verdicts[INV2])
	}
	if rep.Verdicts[INV4] != VerdictOK {
		t.Errorf("INV4 判定 = %s, want ok", rep.Verdicts[INV4])
	}
	// 留证：invariant_check 里有行，且带取值来源
	checks, err := st.LatestInvariantChecks(ctx, INV1)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks) == 0 {
		t.Fatal("invariant_check 没有留证行")
	}
	if checks[0].API == "" || checks[0].FieldPath == "" {
		t.Errorf("留证缺取值来源：%+v", checks[0])
	}
	state, _, err := st.GetInvariantState(ctx, INV1)
	if err != nil || state != VerdictViolated {
		t.Errorf("invariant_state = %q err=%v, want violated", state, err)
	}
}
