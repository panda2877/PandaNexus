// assets.go BR-4 §3「可选（默认关）」落地项：logo（clearlogo）/ 剧照（fanart_N）/ 演员头像（person/）。
//
// 口径（docs/tech/br-04-metadata-scraping.md §3 落地清单）：
//   - 默认全部关闭（保持既有部署行为不变），由 metadata.assets 开关控制；
//   - 附加图片取不到 / 下载失败 / 写盘失败，都**不影响** nfo 与 poster/fanart 的落地，
//     只记日志并计入统计（BR-4 §3 的降级口径）；
//   - 落地目录与既有 nfo / poster / fanart 完全同目录（由 writer 复用同一目录计算）；
//   - 幂等（内容相同不重写）+ 原子写（临时文件 + rename）：复用 writer.go 的 writeAtomicFile；
//   - 限速：所有下载都经 internal/ratelimit 的同一节流器（复用 tmdb.go 的 fetchImage / do）；
//   - Emby 侧不变量见 docs/tech/br-08-invariant-guard.md：Emby 只读本地文件，不触发任何刮削。
package metadata

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// assetLogoBase 是 logo 的文件名主干（Emby 识别 clearlogo.*）。
	assetLogoBase = "clearlogo"
	// assetPersonDir 是 Emby 读取演员本地头像的子目录名。
	assetPersonDir = "person"
	// assetStillStart 是剧照起始编号：fanart.jpg 已作主背景保留，剧照从 fanart_2.jpg 开始，不覆盖它。
	assetStillStart = 2
	// assetMaxFileNameLen 是演员名清洗后的最大长度（防超长文件名）。
	assetMaxFileNameLen = 80
)

// 附加图片抓取结果的短期缓存参数：同一 tmdb_id 的 zh/en 两次抓取（语言回退）
// 只取一次图，避免重复出网；剧集分集连续刮削时也复用同一份附加图片。
const (
	assetsCacheTTL = 5 * time.Minute
	assetsCacheMax = 64
)

// AssetsConfig 是「可选落地项」开关（BR-4 §3 落地清单的可选行：logo / 演员头像 / 剧照）。
// 零值 = 全部关闭（不请求、不落地），保持既有部署行为不变。
type AssetsConfig struct {
	Enabled         bool // 总开关：关闭时完全不请求附加图片
	Logo            bool // 是否落地 clearlogo（logo）
	Stills          bool // 是否落地剧照 fanart_N.jpg
	PersonHeadshots bool // 是否落地演员头像 person/<演员名>.jpg
	MaxStills       int  // 单条目最多几张剧照（<=0 用缺省值）
	MaxHeadshots    int  // 单条目最多几个演员头像（<=0 用缺省值）
}

// Asset 是一张待落地的附加图片（字节在抓取阶段已拿到）。
type Asset struct {
	Dir  string // 相对条目目录的子目录（"" = 条目目录本身；"person" = person/）
	Name string // 文件名（不含子目录）
	Data []byte // 图片字节
}

// valid 报告这张图是否可以落地（必须有文件名与字节）。
func (a Asset) valid() bool {
	return strings.TrimSpace(a.Name) != "" && len(a.Data) > 0
}

// label 返回落地清单里的显示名（person 子目录显示为 "person/演员名.jpg"）。
func (a Asset) label() string {
	if a.Dir == "" {
		return a.Name
	}
	return filepath.Join(a.Dir, a.Name)
}

// StillFileName 返回第 i 张剧照的文件名（i 从 1 开始：1 → fanart_2.jpg、2 → fanart_3.jpg…）。
// fanart.jpg 是主背景（详情接口的 backdrop），剧照不覆盖它。
func StillFileName(i int, ext string) string {
	if i < 1 {
		i = 1
	}
	return fmt.Sprintf("fanart_%d%s", i+assetStillStart-1, normalizeExt(ext, ".jpg"))
}

// LogoFileName 返回 logo 文件名：TMDB 的 logo 一般是 PNG，故默认 clearlogo.png；
// 非 PNG 时按原格式落 clearlogo.<ext>（Emby 按 clearlogo.* 识别，不挑扩展名）。
func LogoFileName(ext string) string {
	return assetLogoBase + normalizeExt(ext, ".png")
}

// PersonFileName 返回演员头像的相对路径 person/<演员名><ext>。
// Emby 会自动读取同目录 person/ 下的本地头像。
func PersonFileName(name, ext string) string {
	return filepath.Join(assetPersonDir, personFileName(name, ext))
}

// personFileName 返回演员头像的文件名（不含 person/ 子目录）。
func personFileName(name, ext string) string {
	return sanitizeFileName(name) + normalizeExt(ext, ".jpg")
}

// normalizeExt 规整扩展名：转小写、只保留字母数字，非法或为空时用 fallback。
func normalizeExt(ext, fallback string) string {
	e := strings.ToLower(strings.TrimSpace(ext))
	e = strings.TrimPrefix(e, ".")
	if e == "" {
		return fallback
	}
	for _, r := range e {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') {
			return fallback
		}
	}
	return "." + e
}

// sanitizeFileName 清洗演员名：去掉路径分隔符与文件系统非法字符，避免写到子目录或越权路径。
func sanitizeFileName(name string) string {
	n := strings.TrimSpace(name)
	n = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		}
		if r < 0x20 {
			return '_'
		}
		return r
	}, n)
	n = strings.Trim(n, " .")
	if n == "" {
		return "unknown"
	}
	if runes := []rune(n); len(runes) > assetMaxFileNameLen {
		n = string(runes[:assetMaxFileNameLen])
	}
	return n
}

// Assets 返回卡片上待落地的附加图片（logo → 剧照 → 演员头像）。
// 无文件名或无字节的条目直接过滤（宁可不写，也不写空文件）。
func (c Card) Assets() []Asset {
	var out []Asset
	if c.Logo.valid() {
		out = append(out, c.Logo)
	}
	for _, a := range c.Stills {
		if a.valid() {
			out = append(out, a)
		}
	}
	for _, a := range c.PersonImages {
		if a.valid() {
			out = append(out, a)
		}
	}
	return out
}

// assetBundle 是一次抓取取到的附加图片集合（logo / 剧照 / 演员头像）。
type assetBundle struct {
	logo   Asset
	stills []Asset
	people []Asset
}

// empty 报告这批附加图片是否一张都没取到（用于决定是否入缓存）。
func (b assetBundle) empty() bool {
	return !b.logo.valid() && len(b.stills) == 0 && len(b.people) == 0
}

// apply 把这批附加图片挂到卡片上（Card 定义见 nfo.go）。
func (b assetBundle) apply(c *Card) {
	if c == nil {
		return
	}
	c.Logo = b.logo
	c.Stills = b.stills
	c.PersonImages = b.people
}

// assetsCache 是附加图片抓取结果的短期缓存（避免语言回退 / 分集连刮时重复出网取图）。
type assetsCache struct {
	mu    sync.Mutex
	items map[string]assetsCacheItem
	order []string // FIFO 淘汰顺序
}

type assetsCacheItem struct {
	at     time.Time
	bundle assetBundle
}

func newAssetsCache() *assetsCache {
	return &assetsCache{items: map[string]assetsCacheItem{}}
}

// get 取缓存中的附加图片（过期视为未命中）。
func (c *assetsCache) get(key string) (assetBundle, bool) {
	if c == nil {
		return assetBundle{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		return assetBundle{}, false
	}
	if time.Since(it.at) > assetsCacheTTL {
		c.removeLocked(key)
		return assetBundle{}, false
	}
	return it.bundle, true
}

// put 写入缓存（超出上限按 FIFO 淘汰最旧的一条）。
func (c *assetsCache) put(key string, b assetBundle) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[key]; !ok {
		c.order = append(c.order, key)
	}
	c.items[key] = assetsCacheItem{at: time.Now(), bundle: b}
	for len(c.order) > assetsCacheMax {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.items, oldest)
	}
}

// removeLocked 删掉一条缓存（调用方已持锁）。
func (c *assetsCache) removeLocked(key string) {
	delete(c.items, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}
