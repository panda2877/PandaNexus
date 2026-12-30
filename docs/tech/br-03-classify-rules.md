# BR-3 分类规则（U-6 定稿，2026-12-30 用户确认并落地）

> 依据 2026-12-30 用户拍板：
> ① 栏目内容（坑王驾到等）→ `电视剧/综艺`；② 二级目录按现有「已整理」库逻辑，补 `欧美剧`/`日韩剧`；③ 粤语 `cn` 并入华语；④ 38 条误配等①定完统一回滚；⑤ 权重按预研建议；⑥ 规则先出稿待确认。
> 已整理库实测结构：`/影视/整理/{电视剧,电影}`，电视剧下 `国产剧/国漫/欧美漫/日番/综艺`，电影下 `动画电影/华语电影/外语电影`；目录命名带 `{tmdbid=xxx}` 后缀（如 `坑王驾到 (2016) {tmdbid=74747}`）。

## 1. 目标目录结构（对齐已整理）

```
影视/整理/
├─ 电影/
│  ├─ 动画电影/
│  ├─ 华语电影/
│  └─ 外语电影/
└─ 电视剧/
   ├─ 综艺/
   ├─ 国产剧/
   ├─ 国漫/
   ├─ 欧美漫/
   ├─ 日番/
   ├─ 欧美剧/
   └─ 日韩剧/
```

## 2. 代码侧前置改造（规则 JSON 之外，必须做）

1. **一级目录改名**：`internal/strm/strm.go` 的 `kindSeries = "剧集"` → `"电视剧"`（`kindMovie` 保持 `"电影"`）。
2. **目录名加 `{tmdbid=xxx}` 后缀**：`titleWithYear` 增加 tmdbID 参数，`片名 (年份) {tmdbid=12345}`；tmdbID=0 时不加。
3. **规则条件增加 `kind`**：`Condition` 新增 `Kind []string`（`movie`/`series`），因为电影与电视剧的二级目录命名空间不同（`华语电影` vs `国产剧`），同一套 language 条件无法区分。
4. **解析/匹配（配合栏目绑定）**：剥离中文季后缀 `第N季`；`(YYYYMMDD)` 作为 air_date 不当 Year；保留中文括号序号；父目录纳入标题；集名匹配 TMDB episode name（去空格归一）；支持「父栏目绑定」（`待整理/S02|S03|S04` 绑定《坑王驾到》TMDB 74747）。

## 3. 分类规则 JSON（`organize.rules_file`）

```json
{
  "rules": [
    { "name": "综艺", "when": { "kind": ["series"], "genre": ["脱口秀", "真人秀", "综艺", "评书"] }, "target": "综艺" },
    { "name": "动画电影", "when": { "kind": ["movie"], "genre": ["动画", "Animation"] }, "target": "动画电影" },
    { "name": "国漫", "when": { "kind": ["series"], "genre": ["动画", "Animation"], "language": ["zh", "cn"] }, "target": "国漫" },
    { "name": "日番", "when": { "kind": ["series"], "genre": ["动画", "Animation"], "language": ["ja"] }, "target": "日番" },
    { "name": "欧美漫", "when": { "kind": ["series"], "genre": ["动画", "Animation"], "language": ["en"] }, "target": "欧美漫" },
    { "name": "国产剧", "when": { "kind": ["series"], "language": ["zh", "cn"] }, "target": "国产剧" },
    { "name": "日韩剧", "when": { "kind": ["series"], "language": ["ja", "ko"] }, "target": "日韩剧" },
    { "name": "欧美剧", "when": { "kind": ["series"], "language": ["en"] }, "target": "欧美剧" },
    { "name": "华语电影", "when": { "kind": ["movie"], "language": ["zh", "cn"] }, "target": "华语电影" },
    { "name": "外语电影", "when": { "kind": ["movie"] }, "target": "外语电影" }
  ]
}
```

说明：条件内字段间 AND、列表内 OR；按顺序首个命中生效。`language` 用 TMDB 原始码（`zh`/`cn`/`ja`/`ko`/`en`），`genre` 用 TMDB zh-CN 名（`动画`/`脱口秀`…，兼容英文 `Animation`）。未命中任何规则 → `未分类` 兜底。

## 4. 权重配置（`organize.weights`，已同意）

```json
{
  "threshold": 0.5,
  "weights": {
    "exact": 1.0,
    "contains": 0.45,
    "other": 0.2,
    "year_match": 0.2,
    "year_mismatch": -0.6
  }
}
```

- `contains` 0.7 → 0.45（低于 threshold）：31 条同名误配自动转未识别。
- `year_mismatch` -0.3 → -0.6，**仅 movie** 生效（剧集 `(YYYYMMDD)` 是播出日、`first_air_date` 是首播年）。
- `c.Score` 封顶 0.3 或移除，防外部相关度绕过阈值。
- Kind 双查必须与「短名闸门 + 收紧 contains」捆绑。

## 5. 预期产出示例

- 坑王驾到任意集（含原误配的 封神/因果报/全家福/人间正道 段子名文件）：
  `电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 02/坑王驾到 (2016) - S02E01 - 1080p.mp4`
- 华语电影：`电影/华语电影/晴雅集 (2020) {tmdbid=757860}/晴雅集 (2020) - 1080p.mkv`
- 外语电影：`电影/外语电影/因果报应 (2024) {tmdbid=...}/...`（ta 语言，按已整理逻辑归外语电影）

## 6. 实施结果（2026-12-30，已执行）

- [x] 代码改造：`8db2d40`（`Condition.Kind` / `Meta.Kind` + 新 `DefaultRules()` 10 条；`strm.go` 剧集→`电视剧` + `{tmdbid=xxx}` 后缀；解析器/匹配器/权重/短名闸门/集名与 air_date 定位/`organize.series_bindings` 父栏目绑定）、`9c69481`（规则对照夹具跟随新目录名）、`a3ae1e9`（集名候选支持副标题前缀，唯一命中约束）
- [x] 规则文件：`deploy/rules.json` 已写入服务器 `/opt/pandanexus/rules.json`，`config.yaml` 配 `organize.rules_file`、`series_bindings`（S02/S03/S04 → 坑王驾到 TMDB 74747）、`weights`（contains 0.45 / year_mismatch -0.6 / c.Score 封顶 0.3）
- [x] 回滚与重跑：新增 `pandanexus probe rollback`（`38ad061`，`P115Mover.MoveFromLibraryToInbox`）把脏目录 181 条移回待整理 → 重跑全部 done：`media_item` 已刮削 181（`电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 02|03|04`）+ 已入库 1（扬名立万），`organize_task` done 181，`unmatched_item` 0
- [x] 修复：4 位集号 `S02E0101` → E101（`parse.go` `episodeRe` `\d{1,4}`）；副标题前缀集名匹配（`episode.go` `episodeNameCandidates` 取分隔符前前缀候选，靠唯一命中判定）
- 不做：115 媒体库根下旧空目录（`电影/华语`、`电影/未分类`、`剧集/华语`、`未识别`）**不清理**（Emby 不扫无媒体文件的目录，BR-3 统计读 DB 不读盘）；旧盒子二级分类规则导出（`M-5`）降级为可选并并入 `U-2`，不再作为 BR-3 待办
