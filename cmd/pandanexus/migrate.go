package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"pandanexus/internal/config"
	"pandanexus/internal/embyclient"
	"pandanexus/internal/library"
	"pandanexus/internal/organize"
	"pandanexus/internal/report"
	"pandanexus/internal/store"
)

// runMigrate 是 BR-12（迁移与切换）的运维 CLI：
//
//	pandanexus migrate --config FILE --action snapshot        [--emby-dir DIR] [--share-config FILE] [--json]
//	pandanexus migrate --config FILE --action rollback-plan   --baseline ID [--current ID] [--out FILE] [--format md|json]
//	pandanexus migrate --config FILE --action emby-digest     --dir DIR [--exclude cache,logs] [--json]
//	pandanexus migrate --config FILE --action emby-progress   --out FILE [--emby-auth-db PATH]
//	pandanexus migrate --config FILE --action progress-diff   --before FILE --after FILE [--min-rate 1.0] [--json]
//	pandanexus migrate --config FILE --action path-check      [--root DIR] [--expect-redirect] [--json]
//	pandanexus migrate --config FILE --action rules-export    --out FILE [--json]
//	pandanexus migrate --config FILE --action rules-import    --file FILE
//	pandanexus migrate --config FILE --action runs            [--limit N] [--json]
//
// 全部只读旧环境：新增记录只写本机 SQLite 的 migration_run / migration_check 与 config_snapshot。
// 验收口径：progress-diff 对应 BR-A10（保留率 100%），path-check 对应 BR-A11（路径失配 0）。
func runMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	cfgPath := fs.String("config", "/opt/pandanexus/config.yaml", "config.yaml 路径")
	action := fs.String("action", "snapshot", "snapshot|rollback-plan|emby-digest|emby-progress|progress-diff|path-check|rules-export|rules-import|runs")
	jsonOut := fs.Bool("json", false, "以 JSON 输出")
	outPath := fs.String("out", "", "输出/写入文件路径（空 = 标准输出）")
	embyDir := fs.String("emby-dir", "", "snapshot：Emby 配置目录（计算内容摘要）")
	shareConfig := fs.String("share-config", "", "snapshot：Samba/NFS 配置文件路径（只记摘要，不读明文）")
	authDB := fs.String("emby-auth-db", "", "Emby authentication.db 路径（emby.api_key 为空时取回 API Key）")
	baseline := fs.Int64("baseline", 0, "rollback-plan：基线快照 id")
	current := fs.Int64("current", 0, "rollback-plan：当前快照 id（0 = 最新快照）")
	oldHost := fs.String("old-host", "", "rollback-plan：旧环境标识（默认「旧环境」）")
	newHost := fs.String("new-host", "", "rollback-plan：新宿主标识（默认「新宿主」）")
	frpEntry := fs.String("frp-entry", "", "rollback-plan：frp 入口说明")
	targetConfig := fs.String("target-config", "", "rollback-plan：新宿主 config 路径（默认 /opt/pandanexus/config.yaml）")
	oldHealthURL := fs.String("old-health-url", "", "rollback-plan：旧环境健康检查基地址")
	dir := fs.String("dir", "", "emby-digest：Emby 配置目录")
	exclude := fs.String("exclude", "", "emby-digest：排除目录名（逗号分隔，默认 cache/log/logs/transcodes）")
	before := fs.String("before", "", "progress-diff：迁移前指纹 JSON")
	after := fs.String("after", "", "progress-diff：迁移后指纹 JSON")
	minRate := fs.Float64("min-rate", 1.0, "progress-diff：可接受的最低保留率（验收口径 1.0）")
	rootFlag := fs.String("root", "", "path-check：媒体库根目录（默认 media.root）")
	expectRedirect := fs.Bool("expect-redirect", false, "path-check：要求 .strm 内容为 /play/<pickcode> 换链地址")
	file := fs.String("file", "", "rules-import：规则 JSON 文件")
	format := fs.String("format", "md", "rollback-plan：输出格式 md|json")
	limit := fs.Int("limit", 30, "runs：最近运行记录条数")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return fmt.Errorf("migrate: 不支持位置参数 %v", fs.Args())
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	rsvc := report.NewService(st, report.Config{Dir: cfg.Data.Dir})

	switch strings.ToLower(strings.TrimSpace(*action)) {
	case "snapshot":
		return migrateSnapshot(ctx, cfg, st, rsvc, *embyDir, *shareConfig, *authDB, *jsonOut)
	case "rollback-plan":
		return migrateRollbackPlan(ctx, st, *baseline, *current, map[string]string{
			"old_host": *oldHost, "new_host": *newHost, "frp_entry": *frpEntry,
			"config_path": *targetConfig, "old_health_url": *oldHealthURL,
		}, *format, *outPath, *jsonOut)
	case "emby-digest":
		return migrateEmbyDigest(ctx, st, *dir, *exclude, *jsonOut, *outPath)
	case "emby-progress":
		return migrateEmbyProgress(ctx, cfg, st, *authDB, *outPath)
	case "progress-diff":
		return migrateProgressDiff(ctx, st, *before, *after, *minRate, *jsonOut)
	case "path-check":
		return migratePathCheck(ctx, cfg, st, *rootFlag, *expectRedirect, *jsonOut)
	case "rules-export":
		return migrateRulesExport(ctx, st, *outPath, *jsonOut)
	case "rules-import":
		return migrateRulesImport(ctx, st, *file)
	case "runs":
		return migrateRuns(ctx, st, *limit, *jsonOut)
	default:
		return fmt.Errorf("migrate: 未知 --action %q（snapshot|rollback-plan|emby-digest|emby-progress|progress-diff|path-check|rules-export|rules-import|runs）", *action)
	}
}

// embyBaseAndKey 解析 Emby 基地址与 API Key（配置优先，api_key 为空时可从 authentication.db 取回）。
func embyBaseAndKey(cfg config.Config, authDB string) (string, string) {
	base := strings.TrimSpace(cfg.Emby.BaseURL)
	if base == "" {
		base = "http://127.0.0.1:8096"
	}
	key := strings.TrimSpace(cfg.Emby.APIKey)
	if key == "" && strings.TrimSpace(authDB) != "" {
		if k, err := embyclient.ReadApiKeyFromAuthDB(authDB); err == nil {
			key = strings.TrimSpace(k)
		}
	}
	return base, key
}

func migrationRunStart(ctx context.Context, st *store.Store, phase string, snapshotID int64, detail any) (int64, error) {
	b, _ := json.Marshal(detail)
	return st.CreateMigrationRun(ctx, phase, snapshotID, string(b))
}

func migrationRunFinish(ctx context.Context, st *store.Store, id int64, result string, detail any) error {
	b, _ := json.Marshal(detail)
	return st.FinishMigrationRun(ctx, id, result, string(b))
}

func printJSONAny(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// migrateSnapshot 生成 BR-12.3 迁移前现状快照（复用 BR-11 的 Snapshot/SaveSnapshot，凭据一律打码）。
func migrateSnapshot(ctx context.Context, cfg config.Config, st *store.Store, rsvc *report.Service, embyDir, shareConfig, authDB string, jsonOut bool) error {
	// 配置整体进快照（Redact 会摘掉 cookie/password/secret/token/apikey/webhook）。
	var cfgMap map[string]any
	if b, err := json.Marshal(cfg); err == nil {
		_ = json.Unmarshal(b, &cfgMap)
	}

	var rules []any
	var notes []string
	if rs, err := organize.ExportRules(ctx, st); err != nil {
		notes = append(notes, "分类规则未导出: "+err.Error())
	} else {
		for _, r := range rs.Rules {
			rules = append(rules, r)
		}
	}

	var exposures []string
	if items, err := st.ListExposureItems(ctx); err != nil {
		notes = append(notes, "暴露面未读取: "+err.Error())
	} else {
		for _, e := range items {
			exposures = append(exposures, fmt.Sprintf("%s addr=%s public=%t auth=%s risk=%s",
				e.Service, e.Addr, e.PublicVisible, e.AuthState, e.RiskLevel))
		}
	}

	base, key := embyBaseAndKey(cfg, authDB)
	client := embyclient.New(base, key)
	switches := map[string]any{
		"base_url":    base,
		"media_mount": cfg.Emby.MediaMount,
	}
	embyData := map[string]any{}
	if libs, err := client.ListLibraries(ctx); err != nil {
		notes = append(notes, "Emby 库清单未读取: "+err.Error())
	} else {
		paths := []string{}
		for _, l := range libs {
			for _, p := range l.Locations {
				paths = append(paths, p)
			}
		}
		switches["library_paths"] = paths
		switches["library_count"] = len(libs)
	}
	if strings.TrimSpace(embyDir) != "" {
		sum, err := embyclient.ConfigDirDigest(embyDir)
		if err != nil {
			return fmt.Errorf("migrate snapshot: Emby 配置目录摘要失败: %w", err)
		}
		embyData["config_dir"] = sum
	}
	if fps, err := client.ExtractProgress(ctx); err == nil {
		embyData["progress_count"] = len(fps)
		embyData["progress_digest"] = embyclient.ProgressDigest(fps)
	} else {
		notes = append(notes, "Emby 观看进度未读取: "+err.Error())
	}

	share := map[string]any{}
	if p := strings.TrimSpace(shareConfig); p != "" {
		info, statErr := os.Stat(p)
		if statErr != nil {
			return fmt.Errorf("migrate snapshot: 读取共享配置失败: %w", statErr)
		}
		b, readErr := os.ReadFile(p)
		if readErr != nil {
			return fmt.Errorf("migrate snapshot: 读取共享配置失败: %w", readErr)
		}
		h := sha256.Sum256(b)
		share = map[string]any{"path": p, "bytes": info.Size(), "sha256": hex.EncodeToString(h[:])}
	}

	hostname, _ := os.Hostname()
	proxySummary := fmt.Sprintf("proxy.configured=%t routes=%d controller=%t group=%s",
		strings.TrimSpace(cfg.Proxy.URL) != "", len(cfg.Proxy.Routes), strings.TrimSpace(cfg.Proxy.Controller) != "", cfg.Proxy.Group)
	notes = append(notes, "snapshot_at="+time.Now().UTC().Format(time.RFC3339))

	snap := report.BuildMigrationSnapshot(report.MigrationSnapshotInput{
		Hostname:     hostname,
		Config:       cfgMap,
		Rules:        rules,
		Exposures:    exposures,
		EmbySwitches: switches,
		ProxySummary: proxySummary,
		EmbyData:     embyData,
		Share:        share,
		Notes:        notes,
	})
	id, sha, err := rsvc.SaveSnapshot(ctx, snap)
	if err != nil {
		return err
	}
	detail := map[string]any{"snapshot_id": id, "sha": sha, "notes": notes}
	runID, rerr := migrationRunStart(ctx, st, "snapshot", id, detail)
	result := "ok"
	if rerr != nil {
		result = "error"
	}
	if rerr == nil {
		_ = migrationRunFinish(ctx, st, runID, result, detail)
	}
	if jsonOut {
		return printJSONAny(map[string]any{"snapshot_id": id, "sha": sha, "run_id": runID, "notes": notes})
	}
	fmt.Printf("snapshot_id=%d\nsha=%s\nrun_id=%d\n", id, sha, runID)
	for _, n := range notes {
		fmt.Println("note:", n)
	}
	return nil
}

// migrateRollbackPlan 生成 BR-12.4 回滚预案（Markdown/JSON），旧环境全程只读。
func migrateRollbackPlan(ctx context.Context, st *store.Store, baselineID, currentID int64, opts map[string]string, format, outPath string, jsonOut bool) error {
	if baselineID <= 0 {
		return errors.New("migrate rollback-plan: --baseline 必填（基线快照 id）")
	}
	baseCS, err := st.GetConfigSnapshot(ctx, baselineID)
	if err != nil {
		return fmt.Errorf("migrate rollback-plan: 读取基线快照 %d 失败: %w", baselineID, err)
	}
	baselineSnap, err := report.MigrationSnapshotFromStore(ctx, st, baselineID)
	if err != nil {
		return err
	}
	if currentID <= 0 {
		latest, lerr := st.LatestConfigSnapshots(ctx, 1)
		if lerr != nil {
			return lerr
		}
		if len(latest) == 0 {
			return errors.New("migrate rollback-plan: 没有可用快照作为当前快照")
		}
		currentID = latest[0].ID
	}
	currentSnap, err := report.MigrationSnapshotFromStore(ctx, st, currentID)
	if err != nil {
		return err
	}
	steps := report.BuildRollbackPlan(baselineID, baseCS.SHA, currentSnap, baselineSnap, opts)
	detail := map[string]any{"baseline": baselineID, "current": currentID, "steps": steps}
	runID, _ := migrationRunStart(ctx, st, "rollback-plan", baselineID, detail)
	if runID > 0 {
		_ = migrationRunFinish(ctx, st, runID, "ok", detail)
	}

	var content []byte
	f := strings.ToLower(strings.TrimSpace(format))
	if jsonOut {
		f = "json"
	}
	switch f {
	case "json":
		content, err = json.MarshalIndent(map[string]any{
			"baseline_snapshot_id": baselineID, "baseline_sha": baseCS.SHA,
			"current_snapshot_id": currentID, "steps": steps,
		}, "", "  ")
		if err != nil {
			return err
		}
		content = append(content, '\n')
	case "md":
		content = []byte(report.RollbackPlanMarkdown(steps))
	default:
		return fmt.Errorf("migrate rollback-plan: 未知 --format %q（md|json）", format)
	}
	if strings.TrimSpace(outPath) != "" {
		if err := os.WriteFile(outPath, content, 0o644); err != nil {
			return err
		}
		fmt.Printf("已写入回滚预案 %d 字节到 %s\n", len(content), outPath)
		return nil
	}
	_, err = os.Stdout.Write(content)
	return err
}

// migrateEmbyDigest 计算 Emby 配置目录内容摘要（BR-12.3）。
func migrateEmbyDigest(ctx context.Context, st *store.Store, dir, exclude string, jsonOut bool, outPath string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("migrate emby-digest: --dir 必填")
	}
	opts := embyclient.ConfigDirOptions{}
	if strings.TrimSpace(exclude) != "" {
		for _, e := range strings.Split(exclude, ",") {
			if e = strings.TrimSpace(e); e != "" {
				opts.ExcludeDirs = append(opts.ExcludeDirs, e)
			}
		}
	}
	sum, err := embyclient.ConfigDirDigestWithOptions(dir, opts)
	if err != nil {
		return err
	}
	detail := map[string]any{"root": sum.Root, "tree_digest": sum.TreeDigest, "files": len(sum.Files), "total_bytes": sum.TotalBytes, "skipped": sum.Skipped}
	runID, _ := migrationRunStart(ctx, st, "emby-digest", 0, detail)
	if runID > 0 {
		_ = migrationRunFinish(ctx, st, runID, "ok", detail)
	}
	var b []byte
	if jsonOut {
		b, err = json.MarshalIndent(sum, "", "  ")
		if err != nil {
			return err
		}
		b = append(b, '\n')
	} else {
		b = []byte(fmt.Sprintf("root=%s\ntree_digest=%s\nfiles=%d\ntotal_bytes=%d\nskipped=%s\n",
			sum.Root, sum.TreeDigest, len(sum.Files), sum.TotalBytes, strings.Join(sum.Skipped, ",")))
	}
	if strings.TrimSpace(outPath) != "" {
		if err := os.WriteFile(outPath, b, 0o644); err != nil {
			return err
		}
		fmt.Printf("已写入摘要到 %s\n", outPath)
		return nil
	}
	_, err = os.Stdout.Write(b)
	return err
}

// migrateEmbyProgress 采集 Emby 观看进度/收藏指纹并落 JSON 文件（迁移前后各采一次供 progress-diff）。
func migrateEmbyProgress(ctx context.Context, cfg config.Config, st *store.Store, authDB, outPath string) error {
	if strings.TrimSpace(outPath) == "" {
		return errors.New("migrate emby-progress: --out 必填")
	}
	base, key := embyBaseAndKey(cfg, authDB)
	client := embyclient.New(base, key)
	fps, err := client.ExtractProgress(ctx)
	if err != nil {
		return err
	}
	if fps == nil {
		fps = []embyclient.ProgressFingerprint{}
	}
	b, err := json.MarshalIndent(fps, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.WriteFile(outPath, b, 0o644); err != nil {
		return err
	}
	detail := map[string]any{"out": outPath, "count": len(fps), "digest": embyclient.ProgressDigest(fps)}
	runID, _ := migrationRunStart(ctx, st, "emby-progress", 0, detail)
	if runID > 0 {
		_ = migrationRunFinish(ctx, st, runID, "ok", detail)
	}
	fmt.Printf("已写入 %d 条进度指纹到 %s（digest=%s）\n", len(fps), outPath, detail["digest"])
	return nil
}

func loadProgressFingerprints(path string) ([]embyclient.ProgressFingerprint, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("路径为空")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fps []embyclient.ProgressFingerprint
	if err := json.Unmarshal(b, &fps); err != nil {
		return nil, err
	}
	return fps, nil
}

// migrateProgressDiff 对比迁移前后进度/收藏指纹，按 BR-A10 断言保留率 100%。
func migrateProgressDiff(ctx context.Context, st *store.Store, beforePath, afterPath string, minRate float64, jsonOut bool) error {
	if strings.TrimSpace(beforePath) == "" || strings.TrimSpace(afterPath) == "" {
		return errors.New("migrate progress-diff: --before/--after 必填")
	}
	before, err := loadProgressFingerprints(beforePath)
	if err != nil {
		return fmt.Errorf("migrate progress-diff: 读取 before 失败: %w", err)
	}
	after, err := loadProgressFingerprints(afterPath)
	if err != nil {
		return fmt.Errorf("migrate progress-diff: 读取 after 失败: %w", err)
	}
	rep := embyclient.BuildRetentionReport(before, after)
	ok := rep.Rate+1e-9 >= minRate
	detail := map[string]any{"before_count": rep.BeforeCount, "after_count": rep.AfterCount, "matched": rep.Matched, "rate": rep.Rate, "missing": len(rep.Missing), "changed": len(rep.Changed), "extra": len(rep.Extra)}
	runID, _ := migrationRunStart(ctx, st, "progress-diff", 0, detail)
	if runID > 0 {
		status := "ok"
		if !ok {
			status = "failed"
		}
		_ = st.AddMigrationCheck(ctx, runID, "BR-A10", "progress_retention", fmt.Sprintf(">=%.4f", minRate), fmt.Sprintf("%.4f", rep.Rate), status, fmt.Sprintf("missing=%d changed=%d extra=%d", len(rep.Missing), len(rep.Changed), len(rep.Extra)))
		result := "ok"
		if !ok {
			result = "failed"
		}
		_ = migrationRunFinish(ctx, st, runID, result, detail)
	}
	if jsonOut {
		if err := printJSONAny(map[string]any{"ok": ok, "rate": rep.Rate, "report": rep, "run_id": runID}); err != nil {
			return err
		}
	} else {
		fmt.Printf("保留率 %.2f%%（%d/%d，before=%d after=%d）\n", rep.Rate*100, rep.Matched, rep.BeforeCount, rep.BeforeCount, rep.AfterCount)
		fmt.Printf("missing=%d changed=%d extra=%d\n", len(rep.Missing), len(rep.Changed), len(rep.Extra))
		for _, d := range rep.Missing {
			fmt.Printf("  missing %s/%s %s (%s)\n", d.UserID, d.ItemID, d.ItemName, d.Before)
		}
		for _, d := range rep.Changed {
			fmt.Printf("  changed %s/%s %s %s: %s -> %s\n", d.UserID, d.ItemID, d.ItemName, d.Field, d.Before, d.After)
		}
	}
	if !ok {
		return fmt.Errorf("migrate progress-diff: 保留率 %.4f 低于阈值 %.4f", rep.Rate, minRate)
	}
	return nil
}

// migratePathCheck 执行 BR-12.2 / BR-A11 路径失配检查（0 失配才通过）。
func migratePathCheck(ctx context.Context, cfg config.Config, st *store.Store, rootFlag string, expectRedirect, jsonOut bool) error {
	root := strings.TrimSpace(rootFlag)
	if root == "" {
		root = cfg.Media.Root
	}
	opts := library.PathCheckOptions{
		MediaRoot:      cfg.Media.Root,
		ExpectRedirect: expectRedirect,
	}
	base, key := embyBaseAndKey(cfg, "")
	if strings.TrimSpace(cfg.Emby.BaseURL) != "" || key != "" {
		client := embyclient.New(base, key)
		if libs, err := client.ListLibraries(ctx); err == nil {
			for _, l := range libs {
				opts.EmbyLibraryPaths = append(opts.EmbyLibraryPaths, l.Locations...)
			}
			opts.EmbyLibraryPaths = translateEmbyPaths(opts.EmbyLibraryPaths, cfg.Emby.MediaMount, cfg.Media.Root)
		}
	}
	issues, total, err := library.ScanPaths(ctx, root, st, opts)
	if err != nil {
		return err
	}
	mismatch, byKind := library.SummarizePathIssues(total, issues)
	ok := mismatch == 0
	detail := map[string]any{"root": root, "total": total, "mismatch": mismatch, "by_kind": byKind}
	runID, _ := migrationRunStart(ctx, st, "path-check", 0, detail)
	if runID > 0 {
		status := "ok"
		if !ok {
			status = "failed"
		}
		_ = st.AddMigrationCheck(ctx, runID, "BR-A11", "path_mismatch", "0", fmt.Sprintf("%d", mismatch), status, fmt.Sprintf("total=%d by_kind=%v", total, byKind))
		result := "ok"
		if !ok {
			result = "failed"
		}
		_ = migrationRunFinish(ctx, st, runID, result, detail)
	}
	if jsonOut {
		if err := printJSONAny(map[string]any{"ok": ok, "root": root, "total": total, "mismatch": mismatch, "by_kind": byKind, "issues": issues, "run_id": runID}); err != nil {
			return err
		}
	} else {
		fmt.Printf("root=%s total=%d mismatch=%d by_kind=%v\n", root, total, mismatch, byKind)
		for _, is := range issues {
			fmt.Printf("  [%s] pickcode=%s rel=%s detail=%s\n", is.Kind, is.Pickcode, is.RelPath, is.Detail)
		}
	}
	if !ok {
		return fmt.Errorf("migrate path-check: 路径失配 %d 条（要求 0）", mismatch)
	}
	return nil
}

// translateEmbyPaths 把 Emby 容器内库路径（受 emby.media_mount 前缀约束）映回宿主媒体根，
// 例如 media_mount=/media、hostRoot=/opt/pandanexus/media 时 /media/电影 → /opt/pandanexus/media/电影。
func translateEmbyPaths(paths []string, mediaMount, hostRoot string) []string {
	mount := strings.TrimRight(strings.TrimSpace(mediaMount), "/")
	root := strings.TrimRight(strings.TrimSpace(hostRoot), "/")
	if mount == "" || root == "" {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		clean := strings.TrimRight(strings.TrimSpace(p), "/")
		if clean == mount {
			out = append(out, root)
			continue
		}
		if strings.HasPrefix(clean, mount+"/") {
			out = append(out, root+"/"+strings.TrimPrefix(clean, mount+"/"))
			continue
		}
		out = append(out, p)
	}
	return out
}

// migrateRulesExport 导出分类规则（数据在 DB），原子写入 --out JSON。
func migrateRulesExport(ctx context.Context, st *store.Store, outPath string, jsonOut bool) error {
	rs, err := organize.ExportRules(ctx, st)
	if err != nil {
		return err
	}
	detail := map[string]any{"rules": len(rs.Rules)}
	tryRules := func() {
		runID, _ := migrationRunStart(ctx, st, "rules-export", 0, detail)
		if runID > 0 {
			_ = migrationRunFinish(ctx, st, runID, "ok", detail)
		}
	}
	if strings.TrimSpace(outPath) != "" {
		if err := organize.WriteRulesFile(outPath, rs); err != nil {
			return err
		}
		tryRules()
		fmt.Printf("已导出 %d 条分类规则到 %s\n", len(rs.Rules), outPath)
		return nil
	}
	tryRules()
	b, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// migrateRulesImport 从规则 JSON 文件导入分类规则（幂等，返回写入条数）。
func migrateRulesImport(ctx context.Context, st *store.Store, file string) error {
	if strings.TrimSpace(file) == "" {
		return errors.New("migrate rules-import: --file 必填")
	}
	rs, err := organize.LoadRules(file)
	if err != nil {
		return err
	}
	n, err := organize.ImportRules(ctx, st, rs)
	if err != nil {
		return err
	}
	detail := map[string]any{"file": file, "imported": n, "rules": len(rs.Rules)}
	runID, _ := migrationRunStart(ctx, st, "rules-import", 0, detail)
	if runID > 0 {
		_ = migrationRunFinish(ctx, st, runID, "ok", detail)
	}
	fmt.Printf("已导入 %d 条分类规则（文件共 %d 条）\n", n, len(rs.Rules))
	return nil
}

// migrateRuns 列出最近的迁移运行记录及校验明细。
func migrateRuns(ctx context.Context, st *store.Store, limit int, jsonOut bool) error {
	runs, err := st.ListMigrationRuns(ctx, limit)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(runs))
	for _, r := range runs {
		checks, cerr := st.ListMigrationChecks(ctx, r.ID)
		if cerr != nil {
			return cerr
		}
		out = append(out, map[string]any{"run": r, "checks": checks})
	}
	if jsonOut {
		return printJSONAny(out)
	}
	if len(out) == 0 {
		fmt.Println("暂无迁移运行记录。")
		return nil
	}
	for _, item := range out {
		r := item["run"].(store.MigrationRun)
		checks := item["checks"].([]store.MigrationCheck)
		fmt.Printf("#%d phase=%s result=%s snapshot=%d started=%s\n", r.ID, r.Phase, r.Result, r.SnapshotID, r.StartedAt)
		for _, c := range checks {
			fmt.Printf("  check [%s] %s expected=%s actual=%s status=%s %s\n", c.Kind, c.Name, c.Expected, c.Actual, c.Status, c.Detail)
		}
	}
	return nil
}
