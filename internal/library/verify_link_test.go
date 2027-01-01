package library

import (
	"context"
	"strings"
	"testing"

	"pandanexus/internal/linkprovider"
	"pandanexus/internal/probe"
	"pandanexus/internal/strm"
	"time"
)

func TestVerifyLinkFetchAndCDNAndRecover(t *testing.T) {
	env := newEnv(t, RenewExpire, StateIndexed)
	ctx := context.Background()
	// 入库成 redirect（用带 PlayBaseURL 的 Service 覆盖 env.svc）
	svc, err := NewService(env.st, env.fake, Config{Root: env.root, PlayBaseURL: "https://hub.test/play", DisableWriteback: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.UpdateMediaItemPickcode(ctx, env.item, "pc-pick-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Index(ctx, env.item, 0); err != nil {
		t.Fatal(err)
	}
	before := env.readStrm(t)

	// 1) 正常换链 + 可拉流：check_result=ok，.strm 内容不变（仍是 302 换链地址）
	env.fake.SetDefault(linkprovider.FakeScript{URL: "https://cdn115.example/v1?sign=FRESH1", ExpireAt: env.now.Add(time.Hour)})
	vr, err := svc.VerifyLink(ctx, env.item, "", func(_ context.Context, _ string, opts probe.Options) probe.LinkResult {
		if opts.UA == "" {
			t.Fatal("probe received empty UA while DefaultUA unset (causes 115 CDN 403 mismatch)")
		}
		return probe.LinkResult{Status: 200, ContentType: "video/mp4"}
	})
	if err != nil || !vr.FetchOK || !vr.Playable || vr.CheckResult != "ok" {
		t.Fatalf("happy verify got %+v err=%v", vr, err)
	}
	after := env.readStrm(t)
	if before != after || !strings.Contains(after, "/play/") {
		t.Fatalf("VerifyLink must not change .strm content: before=%q after=%q", before, after)
	}

	// 2) 115 换链返回 403 link_invalid → 降级，且 .strm 仍保留
	env.fake.SetDefault(linkprovider.FakeScript{Status: 403})
	vr2, err := svc.VerifyLink(ctx, env.item, "", func(context.Context, string, probe.Options) probe.LinkResult {
		t.Fatal("CDN probe should not run when 115 fetch fails")
		return probe.LinkResult{}
	})
	if err != nil || vr2.FetchOK || vr2.State != StateDegraded || vr2.FailureKind != strm.FailureLinkInvalid {
		t.Fatalf("403 verify got %+v err=%v", vr2, err)
	}
	if after2 := env.readStrm(t); after2 != before {
		t.Fatalf(".strm should be kept on link_invalid")
	}

	// 3) 降级后恢复换链成功 → 自动恢复已入库
	env.fake.SetDefault(linkprovider.FakeScript{URL: "https://cdn115.example/v2?sign=FRESH2", ExpireAt: env.now.Add(time.Hour)})
	vr3, err := svc.VerifyLink(ctx, env.item, "", func(_ context.Context, _ string, opts probe.Options) probe.LinkResult {
		if opts.UA == "" {
			t.Fatal("recover probe received empty UA")
		}
		return probe.LinkResult{Status: 206, ContentType: "video/mp4", RequestedRange: "bytes=0-1023", ContentRange: "bytes 0-1023/1000"}
	})
	if err != nil || !vr3.Playable || vr3.State != StateIndexed {
		t.Fatalf("recover verify got %+v err=%v", vr3, err)
	}
}

func TestRefreshDisableWritebackKeepsRedirectAndCustomRegen(t *testing.T) {
	env := newEnv(t, RenewExpire, StateIndexed)
	ctx := context.Background()
	svc, err := NewService(env.st, env.fake, Config{Root: env.root, PlayBaseURL: "https://hub.test/play", DisableWriteback: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.UpdateMediaItemPickcode(ctx, env.item, "pc-pick-refresh"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Index(ctx, env.item, 0); err != nil {
		t.Fatal(err)
	}
	// 即使库里这条 link 被标成 direct（模拟旧库遗留），DisableWriteback=true 时 Refresh 也不把 CDN 直链写进 .strm
	l, _ := env.st.GetStrmLink(ctx, env.item)
	l.Mode = ModeDirect
	l.URL = "https://old-cdn.example/expired"
	if _, err := env.st.UpsertStrmLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	env.fake.SetDefault(linkprovider.FakeScript{URL: "https://cdn115.example/fresh-new?sign=XYZ", ExpireAt: env.now.Add(time.Hour)})
	if _, err := svc.Refresh(ctx, env.item); err != nil {
		t.Fatal(err)
	}
	if got := env.readStrm(t); !strings.Contains(got, "https://hub.test/play/") || strings.Contains(got, "sign=XYZ") {
		t.Fatalf("Refresh polluted .strm with CDN direct link: %q", got)
	}
	if l2, _ := env.st.GetStrmLink(ctx, env.item); l2.Mode != ModeRedirect {
		t.Fatalf("strm_link mode should stay redirect, got %s", l2.Mode)
	}

	// 自定义入口前缀重生成：自动补 /play
	item, err := svc.RegenerateItemRedirect(ctx, env.item, "http://134.175.163.213:60725/")
	if err != nil || !item.Written {
		t.Fatalf("RegenerateItemRedirect item=%+v err=%v", item, err)
	}
	m, _ := env.st.GetMediaItem(ctx, env.item)
	if got := env.readStrm(t); got != "http://134.175.163.213:60725/play/"+m.P115Pickcode+"\n" {
		t.Fatalf("custom base strm mismatch: %q", got)
	}
	if _, err := NormalizePlayBaseURL("ftp://bad"); err == nil {
		t.Fatal("ftp scheme should be rejected")
	}
}
