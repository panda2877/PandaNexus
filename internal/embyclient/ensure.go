package embyclient

import (
	"context"
	"fmt"
	"strings"
)

// 媒体库类型（Emby CollectionType）。
const (
	CollectionTypeMovies  = "movies"
	CollectionTypeTVShows = "tvshows"
)

// LibrarySpec 是一个期望存在的媒体库定义。
type LibrarySpec struct {
	Name           string
	CollectionType string
	Location       string
}

// DefaultLibrarySpecs 返回 BR-5 约定的电影 / 电视剧双库定义。
// mount 是 Emby 容器内挂载 media.root 的前缀（emby.media_mount，默认 /media）。
func DefaultLibrarySpecs(mount string) []LibrarySpec {
	m := strings.TrimRight(strings.TrimSpace(mount), "/")
	if m == "" {
		m = "/media"
	}
	return []LibrarySpec{
		{Name: "电影", CollectionType: CollectionTypeMovies, Location: m + "/电影"},
		{Name: "电视剧", CollectionType: CollectionTypeTVShows, Location: m + "/电视剧"},
	}
}

// EnsureAction 是单个库的 ensure 结果。
type EnsureAction string

const (
	// EnsureExisting 已存在同名+同类型+同路径，未写入。
	EnsureExisting EnsureAction = "existing"
	// EnsureCreated 本次新建成功。
	EnsureCreated EnsureAction = "created"
	// EnsureSkipped 演练模式（dry-run）下计划创建但未写入。
	EnsureSkipped EnsureAction = "skipped"
)

// EnsureResult 是单个库的 ensure 结果行。
type EnsureResult struct {
	Name           string
	CollectionType string
	Location       string
	Action         EnsureAction
}

// EnsureOptions 控制 ensure 行为。
type EnsureOptions struct {
	DryRun bool // true 时只检查并报告，不建库
}

// EnsureLibraries 幂等地保证 specs 里的媒体库存在：
//   - 同名库已存在且 CollectionType 与 Location 均匹配 → existing，跳过；
//   - 同名库已存在但类型或路径不一致 → 报错，不新建（避免建出重名错库）；
//   - 缺失 → 按 request body 建库（LibraryOptions 从已有库复制并清空刮削/实时监视）。
func EnsureLibraries(ctx context.Context, c *Client, specs []LibrarySpec, opts EnsureOptions) ([]EnsureResult, error) {
	existing, err := c.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}

	// 先全量校验已存在的库，避免部分创建后才发现冲突。
	byName := make(map[string]VirtualFolder, len(existing))
	for _, f := range existing {
		byName[f.Name] = f
	}
	for _, spec := range specs {
		f, ok := byName[spec.Name]
		if !ok {
			continue
		}
		if f.CollectionType != spec.CollectionType {
			return nil, fmt.Errorf("embyclient: 库 %q 已存在但 CollectionType=%q（期望 %q），未做任何修改",
				spec.Name, f.CollectionType, spec.CollectionType)
		}
		if !containsString(f.Locations, spec.Location) {
			return nil, fmt.Errorf("embyclient: 库 %q 已存在但 Locations=%v 不含期望路径 %q，未做任何修改",
				spec.Name, f.Locations, spec.Location)
		}
	}

	// 模板：优先取已存在的电影库选项，复制后清空刮削/实时监视（守住 INV-1）。
	var template map[string]any
	for _, f := range existing {
		if f.Name == "电影" || f.CollectionType == CollectionTypeMovies {
			if len(f.LibraryOptions) > 0 {
				template = f.LibraryOptions
				break
			}
		}
	}

	results := make([]EnsureResult, 0, len(specs))
	for _, spec := range specs {
		res := EnsureResult{
			Name:           spec.Name,
			CollectionType: spec.CollectionType,
			Location:       spec.Location,
		}
		if _, ok := byName[spec.Name]; ok {
			res.Action = EnsureExisting
			results = append(results, res)
			continue
		}
		if opts.DryRun {
			res.Action = EnsureSkipped
			results = append(results, res)
			continue
		}
		req := CreateLibraryRequest{
			Name:           spec.Name,
			CollectionType: spec.CollectionType,
			RefreshLibrary: true,
			Paths:          []string{spec.Location},
			LibraryOptions: SanitizeLibraryOptions(template),
		}
		if err := c.CreateLibrary(ctx, req); err != nil {
			return results, fmt.Errorf("embyclient: 建库 %q 失败: %w", spec.Name, err)
		}
		res.Action = EnsureCreated
		results = append(results, res)
	}
	return results, nil
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// SanitizeLibraryOptions 复制库选项并清空刮削 / 写回 / 实时监视等 INV-1 相关开关。
// src 为 nil 时返回一组安全的最小默认值。
func SanitizeLibraryOptions(src map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range src {
		out[k] = v
	}
	// INV-1：不刮削、不写回、不预下载图片、不抽章节图、不自动刷新。
	out["EnableRealtimeMonitor"] = false
	out["SaveLocalMetadata"] = false
	out["DownloadImagesInAdvance"] = false
	out["EnableChapterImageExtraction"] = false
	out["ExtractChapterImagesDuringLibraryScan"] = false
	out["AutomaticRefreshIntervalDays"] = 0
	out["PlaceholderMetadataRefreshIntervalDays"] = 0
	out["MetadataSavers"] = []any{}
	// 保留本地 NFO / 图片读取（反向字段：空 = 本地读取全开）。
	out["DisabledLocalMetadataReaders"] = []any{}

	// TypeOptions：保留类型条目（如 Movie/TvShow），但清空所有下载器勾选。
	rawTypeOptions, has := out["TypeOptions"]
	cleaned := []any{}
	if has {
		if list, ok := rawTypeOptions.([]any); ok {
			for _, item := range list {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				nm := map[string]any{}
				for k, v := range m {
					nm[k] = v
				}
				nm["MetadataFetchers"] = []any{}
				nm["ImageFetchers"] = []any{}
				nm["MetadataFetcherOrder"] = []any{}
				nm["ImageFetcherOrder"] = []any{}
				cleaned = append(cleaned, nm)
			}
		}
	}
	out["TypeOptions"] = cleaned
	return out
}
