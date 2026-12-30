// pandanexus 中枢命令行入口。
// 当前包含本地验证所需的子命令：strm path / strm write / store migrate / demo run。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	// 内嵌时区库：transfer.night_window_tz 用 time.LoadLocation，不依赖宿主是否装 tzdata。
	_ "time/tzdata"

	"pandanexus/internal/store"
	"pandanexus/internal/strm"
)

const version = "0.0.1-dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("缺少子命令")
	}
	switch args[0] {
	case "version":
		fmt.Println("pandanexus", version)
		return nil
	case "strm":
		return runStrm(args[1:])
	case "store":
		return runStore(args[1:])
	case "demo":
		return runDemo(args[1:])
	case "transfer":
		return runTransfer(args[1:])
	case "probe":
		return runProbe(args[1:])
	case "library":
		return runLibrary(args[1:])
	case "emby":
		return runEmby(args[1:])
	case "guard":
		return runGuard(args[1:])
	case "notify":
		return runNotify(args[1:])
	case "patrol":
		return runPatrol(args[1:])
	case "report":
		return runReport(args[1:])
	case "snapshot":
		return runSnapshot(args[1:])
	case "migrate":
		return runMigrate(args[1:])
	case "serve":
		return runServe(args[1:])
	case "gateway":
		return runGateway(args[1:])
	case "verify":
		return runVerify(args[1:])
	default:
		usage()
		return fmt.Errorf("未知子命令 %q", args[0])
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `用法:
  pandanexus version
  pandanexus strm path  --kind movie|episode --title T [--year Y] [--category C] [--quality Q] [--season S --episode E]
  pandanexus strm write --root DIR --rel REL --url URL
  pandanexus store migrate --db FILE
  pandanexus demo run [--db FILE] [--root DIR] [--renew-policy expire|on_invalid]
  pandanexus demo p3  [--db FILE] [--root DIR]
  pandanexus probe url  --url URL [--range R] [--cookie C] [--follow] [--json]
  pandanexus library --config FILE --pickcode PC [--action index|show|reset|reset-direct|refresh|play|check|probe|backfill-pickcode|index-batch] [--rel REL] [--file-id ID] [--title T] [--year Y]
  pandanexus library --config FILE --action backfill-pickcode   # 回填条目的 115 pickcode（按整理目标路径精确匹配）
  pandanexus library --config FILE --action index-batch        # 批量把「已刮削且有 pickcode」的条目入库
  pandanexus emby --config FILE --action ensure-libraries [--dry-run] [--media-mount /media]
  pandanexus library --config FILE --action reset-direct [--pickcode PC]  # 把 direct 模式条目批量重置回 redirect（不调 115）
  pandanexus library --config FILE --action baseline-scan [--limit N] [--threshold 0.99] [--run-id ID] [--json]   # BR-5 §12 基线扫描：已入库条目 .strm 链路有效性 + 归因，落 report
  pandanexus library --config FILE --action degrade-drill [--entry URL] [--limit N] [--threshold 0.99] [--run-id ID] [--json]  # 降级演练统计：先手工停中枢（保留 gateway+Emby），再经 /emby 播放探测，落 report
  pandanexus probe strm --file FILE.strm [--json]
  pandanexus probe emby --base URL --item ID [--apikey K] [--expect-file FILE.strm]
  pandanexus probe serve --addr 127.0.0.1:8888 [--ttl 30m] [--emit-strm FILE]
  pandanexus serve [--config /opt/pandanexus/config.yaml] [--addr HOST:PORT]
  pandanexus gateway [--config /opt/pandanexus/config.yaml] [--addr HOST:PORT] [--hub URL]
  pandanexus patrol  [--config /opt/pandanexus/config.yaml] [--json]
  pandanexus report --config FILE --action day    --day YYYYMMDD [--service S] [--json]   # BR-11.2 按日/按服务回看报告原始记录
  pandanexus report --config FILE --action list   [--limit N] [--json]                    # BR-11 最近报告主记录
  pandanexus report --config FILE --action export --from YYYYMMDD --to YYYYMMDD [--format json|md] [--service S] [--out FILE]  # BR-11.3 导出健康摘要
  pandanexus snapshot --config FILE [--db FILE] --action save|list|show|diff|export [--id N] [--a N --b N] [--out FILE] [--json]
  pandanexus migrate --config FILE --action snapshot [--emby-dir DIR] [--share-config FILE] [--json]  # BR-12.3 迁移前现状快照
  pandanexus migrate --config FILE --action rollback-plan --baseline ID [--current ID] [--out FILE] [--format md|json]  # BR-12.4 回滚预案
  pandanexus migrate --config FILE --action emby-digest --dir DIR [--exclude cache,logs] [--json]  # BR-12.3 Emby 配置目录摘要
  pandanexus migrate --config FILE --action emby-progress --out FILE [--emby-auth-db PATH]  # 采集观看进度/收藏指纹
  pandanexus migrate --config FILE --action progress-diff --before FILE --after FILE [--min-rate 1.0] [--json]  # BR-A10 保留率验收
  pandanexus migrate --config FILE --action path-check [--root DIR] [--expect-redirect] [--json]  # BR-A11 路径失配验收
  pandanexus migrate --config FILE --action rules-export --out FILE  # 分类规则导出
  pandanexus migrate --config FILE --action rules-import --file FILE  # 分类规则导入（幂等）
  pandanexus migrate --config FILE --action runs [--limit N] [--json]  # 迁移运行记录
  pandanexus verify [--db FILE] [--root DIR]
`)
}

func runStrm(args []string) error {
	if len(args) == 0 {
		return errors.New("strm: 缺少子命令 path|write")
	}
	switch args[0] {
	case "path":
		fs := flag.NewFlagSet("strm path", flag.ExitOnError)
		kind := fs.String("kind", "movie", "movie|episode")
		title := fs.String("title", "", "片名")
		year := fs.Int("year", 0, "年份")
		category := fs.String("category", "", "二级分类")
		quality := fs.String("quality", "", "质量标记如 1080p")
		season := fs.Int("season", 0, "季")
		episode := fs.Int("episode", 0, "集")
		tmdbID := fs.Int("tmdb_id", 0, "TMDB ID（>0 时目录名带 {tmdbid=xxx} 后缀）")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var (
			p   string
			err error
		)
		if *kind == "episode" {
			p, err = strm.SeriesEpisodeRelPath(*category, *title, *year, *season, *episode, *tmdbID, *quality)
		} else {
			p, err = strm.MovieRelPath(*category, *title, *year, *tmdbID, *quality)
		}
		if err != nil {
			return err
		}
		fmt.Println(p)
		return nil
	case "write":
		fs := flag.NewFlagSet("strm write", flag.ExitOnError)
		root := fs.String("root", "", "媒体库根目录")
		rel := fs.String("rel", "", "相对路径")
		url := fs.String("url", "", "115 直链 URL")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *root == "" || *rel == "" || *url == "" {
			return errors.New("strm write: --root/--rel/--url 均必填")
		}
		changed, err := strm.WriteAtomic(*root, *rel, *url)
		if err != nil {
			return err
		}
		if changed {
			fmt.Println("written:", *rel)
		} else {
			fmt.Println("unchanged:", *rel)
		}
		return nil
	default:
		return fmt.Errorf("strm: 未知子命令 %q", args[0])
	}
}

func runStore(args []string) error {
	if len(args) == 0 {
		return errors.New("store: 缺少子命令 migrate")
	}
	if args[0] != "migrate" {
		return fmt.Errorf("store: 未知子命令 %q", args[0])
	}
	fs := flag.NewFlagSet("store migrate", flag.ExitOnError)
	db := fs.String("db", "pandanexus.db", "SQLite 文件路径")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		return err
	}
	fmt.Println("migrated:", *db)
	return nil
}
