package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"pandanexus/internal/embyclient"
	"pandanexus/internal/library"
	"pandanexus/internal/probe"
)

type linkProbeFunc func(context.Context, string, probe.Options) probe.LinkResult

type linkJobLogItem struct {
	Title  string `json:"title"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// LinkJobSnapshot 是任务快照（可安全 JSON 序列化、不含 mutex、不含直链原文）。
type LinkJobSnapshot struct {
	ID         string           `json:"id"`
	Kind       string           `json:"kind"` // verify | regen
	ScopeLabel string           `json:"scope_label"`
	Status     string           `json:"status"` // running | done
	Total      int              `json:"total"`
	Done       int              `json:"done"`
	OK         int              `json:"ok"`
	Failed     int              `json:"failed"`
	Written    int              `json:"written"`
	Percent    int              `json:"percent"`
	Current    string           `json:"current"`
	StartedAt  string           `json:"started_at"`
	FinishedAt string           `json:"finished_at"`
	Summary    string           `json:"summary"`
	Recent     []linkJobLogItem `json:"recent"`
}

type linkBatchJob struct {
	mu sync.Mutex
	s  LinkJobSnapshot
}

func (j *linkBatchJob) snapshot() LinkJobSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.s
	out.Recent = append([]linkJobLogItem(nil), j.s.Recent...)
	return out
}

func (j *linkBatchJob) setCurrent(title string) {
	j.mu.Lock()
	j.s.Current = title
	j.mu.Unlock()
}

func (j *linkBatchJob) addResult(title string, ok bool, written bool, detail string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.s.Done++
	if ok {
		j.s.OK++
	} else {
		j.s.Failed++
	}
	if written {
		j.s.Written++
	}
	j.s.Recent = append([]linkJobLogItem{{Title: title, OK: ok, Detail: detail}}, j.s.Recent...)
	if len(j.s.Recent) > 30 {
		j.s.Recent = j.s.Recent[:30]
	}
}

func (j *linkBatchJob) finish(summary string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.s.Status = "done"
	j.s.FinishedAt = time.Now().Format(time.RFC3339)
	j.s.Summary = summary
	j.s.Current = ""
}

func (j *linkBatchJob) snapshotWithPct() LinkJobSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.s
	out.Recent = append([]linkJobLogItem(nil), j.s.Recent...)
	if out.Total <= 0 {
		out.Percent = 100
	} else {
		p := out.Done * 100 / out.Total
		if p > 100 {
			p = 100
		}
		out.Percent = p
	}
	return out
}

func (s *Server) getLibraryLinkJob(id string) (LinkJobSnapshot, bool) {
	s.linkJobsMu.Lock()
	defer s.linkJobsMu.Unlock()
	j, ok := s.linkJobs[id]
	if !ok {
		return LinkJobSnapshot{}, false
	}
	snap := j.snapshotWithPct()
	return snap, true
}

func (s *Server) runningLibraryLinkJob() (LinkJobSnapshot, bool) {
	s.linkJobsMu.Lock()
	defer s.linkJobsMu.Unlock()
	for _, j := range s.linkJobs {
		j.mu.Lock()
		st := j.s.Status
		j.mu.Unlock()
		if st == "running" {
			return j.snapshotWithPct(), true
		}
	}
	return LinkJobSnapshot{}, false
}

func (s *Server) startLibraryLinkJob(kind, scopeLabel string, total int, work func(ctx context.Context, j *linkBatchJob)) (LinkJobSnapshot, error) {
	s.linkJobsMu.Lock()
	defer s.linkJobsMu.Unlock()
	if s.linkJobs == nil {
		s.linkJobs = make(map[string]*linkBatchJob)
	}
	for _, existing := range s.linkJobs {
		existing.mu.Lock()
		st := existing.s.Status
		existing.mu.Unlock()
		if st == "running" {
			return LinkJobSnapshot{}, errors.New("已有正在运行的链路任务，请等它完成后再发起（全库任务串行限速，避免触发网盘风控）")
		}
	}
	id := fmt.Sprintf("lj-%s-%d", time.Now().Format("150405"), time.Now().UnixNano()%100000)
	j := &linkBatchJob{s: LinkJobSnapshot{
		ID: id, Kind: kind, ScopeLabel: scopeLabel, Status: "running", Total: total,
		StartedAt: time.Now().Format(time.RFC3339), Recent: []linkJobLogItem{},
	}}
	s.linkJobs[id] = j
	// 只保留最近 12 个已结束任务（防长期运行内存增长）。
	doneCount := 0
	for _, other := range s.linkJobs {
		other.mu.Lock()
		isDone := other.s.Status == "done"
		other.mu.Unlock()
		if isDone {
			doneCount++
		}
	}
	if doneCount > 12 {
		for oid, other := range s.linkJobs {
			if doneCount <= 12 {
				break
			}
			other.mu.Lock()
			isDone := other.s.Status == "done"
			other.mu.Unlock()
			if isDone && oid != id {
				delete(s.linkJobs, oid)
				doneCount--
			}
		}
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				j.finish(fmt.Sprintf("任务异常中止: %v", r))
			}
		}()
		work(ctx, j)
	}()
	return j.snapshotWithPct(), nil
}

// resolveLinkJobIDs 计算批量任务目标条目 ID（去重保持顺序）。
func (s *Server) resolveLinkJobIDs(ctx context.Context, scope string, singleID int64) ([]int64, error) {
	if singleID > 0 {
		if _, err := s.st.GetMediaItem(ctx, singleID); err != nil {
			return nil, fmt.Errorf("条目 #%d 不存在", singleID)
		}
		return []int64{singleID}, nil
	}
	links, err := s.st.ListStrmLinks(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, l := range links {
		if seen[l.MediaItemID] {
			continue
		}
		pick := false
		switch scope {
		case "all":
			pick = true
		case "direct":
			pick = l.Mode == library.ModeDirect
		default: // invalid：链路非 ok 或条目处于降级/失效
			if l.CheckResult != "ok" {
				pick = true
			} else if m, merr := s.st.GetMediaItem(ctx, l.MediaItemID); merr == nil && (m.State == library.StateDegraded || m.State == library.StateInvalid) {
				pick = true
			}
		}
		if pick {
			seen[l.MediaItemID] = true
			ids = append(ids, l.MediaItemID)
		}
	}
	return ids, nil
}

func (s *Server) libraryRedirectURL(msg string, jobID, q string) string {
	return s.libraryRedirectURLKind(false, msg, jobID, q)
}

func (s *Server) libraryRedirectURLKind(isErr bool, msg string, jobID, q string) string {
	v := url.Values{}
	if msg != "" {
		if isErr {
			v.Set("err", msg)
		} else {
			v.Set("msg", msg)
		}
	}
	if jobID != "" {
		v.Set("job", jobID)
	}
	if strings.TrimSpace(q) != "" {
		v.Set("q", q)
	}
	return "/library?" + v.Encode()
}

func (s *Server) refreshEmbyAfterLinkJob(ctx context.Context) string {
	base := strings.TrimSpace(s.cfg.Emby.BaseURL)
	if base == "" {
		base = "http://127.0.0.1:8096"
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := embyclient.New(base, s.cfg.Emby.APIKey).Refresh(rctx); err != nil {
		log.Printf("library-link-job: Emby 刷新失败（不影响 .strm 落盘）: %v", err)
		return "Emby 库刷新调用失败（可稍后在 Emby 手动扫描）"
	}
	return "已触发 Emby 库刷新"
}

func (s *Server) handleLibraryVerifyLinksPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	singleID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("item_id")), 10, 64)
	scope := strings.TrimSpace(r.FormValue("scope"))
	q := r.FormValue("q")
	if s.library == nil || s.st == nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, "媒体库换链服务未就绪（缺少 115 凭据或配置）", "", q), http.StatusSeeOther)
		return
	}
	if scope != "all" {
		scope = "invalid"
	}
	ids, err := s.resolveLinkJobIDs(r.Context(), scope, singleID)
	if err != nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, err.Error(), "", q), http.StatusSeeOther)
		return
	}
	if len(ids) == 0 {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, "当前范围没有需要校验的条目（可切换「全库慢速校验」）", "", q), http.StatusSeeOther)
		return
	}
	scopeLabel := "降级与链路异常项"
	if singleID > 0 {
		scopeLabel = fmt.Sprintf("单条 #%d", singleID)
	} else if scope == "all" {
		scopeLabel = "全库慢速校验"
	}
	gapMS := s.cfg.Patrol.MinGapMS
	if gapMS <= 0 {
		gapMS = 1500
	}
	ua := s.cfg.Playback.DefaultUA
	snap, err := s.startLibraryLinkJob("verify", scopeLabel, len(ids), func(ctx context.Context, j *linkBatchJob) {
		titles := make(map[int64]string, len(ids))
		for i, id := range ids {
			if i > 0 {
				t := time.NewTimer(time.Duration(gapMS) * time.Millisecond)
				select {
				case <-ctx.Done():
					t.Stop()
					j.finish(fmt.Sprintf("任务提前取消：已完成 %d / %d 条", i, len(ids)))
					return
				case <-t.C:
				}
			}
			m, _ := s.st.GetMediaItem(ctx, id)
			title := fmt.Sprintf("#%d", id)
			if m.Title != "" {
				title = m.Title
			}
			titles[id] = title
			j.setCurrent(title)
			var vr library.VerifyLinkResult
			var vErr error
			if s.linkVerifyProbeFn != nil {
				vr, vErr = s.library.VerifyLink(ctx, id, ua, s.linkVerifyProbeFn)
			} else {
				vr, vErr = s.library.VerifyLink(ctx, id, ua)
			}
			if vErr != nil {
				j.addResult(title, false, false, "校验出错："+vErr.Error())
				continue
			}
			j.addResult(title, vr.Playable, false, vr.Detail)
		}
		final := j.snapshot()
		sum := fmt.Sprintf("校验完成：共 %d 条，可播通过 %d，未通过 %d", final.Done, final.OK, final.Failed)
		embyNote := s.refreshEmbyAfterLinkJob(ctx)
		j.finish(sum + "；" + embyNote)
		log.Printf("library-link-job: %s (%s)", idSummary(j), sum)
	})
	if err != nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, err.Error(), "", q), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, s.libraryRedirectURL("已发起 302 换链校验任务", snap.ID, q), http.StatusSeeOther)
}

func idSummary(j *linkBatchJob) string {
	s := j.snapshot()
	return fmt.Sprintf("%s done=%d/%d ok=%d fail=%d", s.ID, s.Done, s.Total, s.OK, s.Failed)
}

func (s *Server) handleLibraryRegenLinksPage(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	singleID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("item_id")), 10, 64)
	scope := strings.TrimSpace(r.FormValue("scope"))
	q := r.FormValue("q")
	playBase, err := library.NormalizePlayBaseURL(r.FormValue("play_base"))
	if err != nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, err.Error(), "", q), http.StatusSeeOther)
		return
	}
	if s.library == nil || s.st == nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, "媒体库换链服务未就绪", "", q), http.StatusSeeOther)
		return
	}
	switch scope {
	case "all", "direct", "invalid":
	default:
		scope = "all"
	}
	ids, err := s.resolveLinkJobIDs(r.Context(), scope, singleID)
	if err != nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, err.Error(), "", q), http.StatusSeeOther)
		return
	}
	if len(ids) == 0 {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, "当前范围没有可重生成 302 换链的条目", "", q), http.StatusSeeOther)
		return
	}
	scopeLabel := "全库统一 302"
	if singleID > 0 {
		scopeLabel = fmt.Sprintf("单条 #%d", singleID)
	} else if scope == "direct" {
		scopeLabel = "仅 direct 直链回写项"
	} else if scope == "invalid" {
		scopeLabel = "降级与链路异常项"
	}
	if playBase != "" {
		scopeLabel += "（入口：" + playBase + "）"
	}
	snap, err := s.startLibraryLinkJob("regen", scopeLabel, len(ids), func(ctx context.Context, j *linkBatchJob) {
		for _, id := range ids {
			if ctx.Err() != nil {
				j.finish("任务提前取消")
				return
			}
			j.setCurrent(fmt.Sprintf("#%d", id))
			m, merr := s.st.GetMediaItem(ctx, id)
			title := fmt.Sprintf("#%d", id)
			if merr == nil && m.Title != "" {
				title = m.Title
			}
			j.setCurrent(title)
			item, rerr := s.library.RegenerateItemRedirect(ctx, id, playBase)
			if rerr != nil {
				j.addResult(title, false, false, "重生成失败："+rerr.Error())
				continue
			}
			detail := "内容已一致（幂等跳过）"
			if item.Written {
				detail = "已原子重写为 302 换链地址"
			}
			j.addResult(title, true, item.Written, detail)
			// 本地写文件极快，仍留少量节奏让进度可读、ctx 可及时取消。
			select {
			case <-ctx.Done():
			case <-time.After(60 * time.Millisecond):
			}
		}
		final := j.snapshot()
		sum := fmt.Sprintf("重新生成完成：共处理 %d 条，成功 %d（实际重写 %d 个 .strm），失败 %d", final.Done, final.OK, final.Written, final.Failed)
		embyNote := s.refreshEmbyAfterLinkJob(ctx)
		j.finish(sum + "；" + embyNote)
		log.Printf("library-link-job: %s (%s)", idSummary(j), sum)
	})
	if err != nil {
		http.Redirect(w, r, s.libraryRedirectURLKind(true, err.Error(), "", q), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, s.libraryRedirectURL("已发起重新生成 302 换链任务", snap.ID, q), http.StatusSeeOther)
}

func (s *Server) handleAPILibraryLinkJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, ok := s.getLibraryLinkJob(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}
