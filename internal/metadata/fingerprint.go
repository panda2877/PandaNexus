package metadata

// fingerprint.go —— 写盘指纹缓存：让「同一部剧的多集」只写一次系列级文件。
//
// 背景（BR-4 口径待办）：BR-3/BR-4 把分集建模为「每集一个 media_item、kind=series」，
// 于是同一部剧的**每个分集**都会把剧集根目录的 tvshow.nfo / poster.jpg / fanart.jpg /
// seasonNN-poster.jpg / clearlogo.* / fanart_2..N.jpg / person/* 全部走一遍写盘流程
// （读整份文件 → 逐字节比对 → 内容相同才跳过）。线上实测：181 个分集 × 约 11 个系列级
// 文件 ≈ 2000 次「读盘 + 比对」，纯浪费 IO，也让人误以为在反复写同一批图。
//
// 这里按**文件路径**记内容指纹（sha256）与写入时的 size/mtime：
//   - 指纹一致且磁盘 size/mtime 未变 ⇒ 磁盘内容就是我们刚写的那份 ⇒ 直接跳过，零读盘；
//   - 指纹不同（TMDB 更新了元数据）⇒ 正常走写盘，内容变了照样更新；
//   - size/mtime 对不上（有人手改了文件）⇒ 退回读盘比对，保持既有「纠正外部改动」的行为。
//
// 缓存只在进程内有效：重启后第一次写仍会读盘比对一次，正确性不受影响。

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sync"
)

// fileFingerprint 是某个文件在「我们写入之后」的指纹。
type fileFingerprint struct {
	hash  string // 内容 sha256（hex）
	size  int64  // 写入时的字节数
	mtime int64  // 写入时的修改时间（UnixNano）
}

// FingerprintCache 是写盘指纹缓存（进程内，线程安全）。
//
// 零值不可用，请用 NewFingerprintCache 构造；传 nil 给 WriteWithCache 即退化为
// 「每次都读盘比对」的原始行为。
type FingerprintCache struct {
	mu sync.Mutex
	m  map[string]fileFingerprint
	// hits 是「零读盘跳过」次数；misses 是「需要读盘比对」次数（首次写、内容变化、
	// 磁盘被外部改动都算 miss）。两者是可观测指标：同一剧的 N 个分集连写时，
	// 剧级文件应当只贡献 1 次 miss，其余走 hit。
	hits   int64
	misses int64
}

// NewFingerprintCache 构造一个空的指纹缓存。
func NewFingerprintCache() *FingerprintCache {
	return &FingerprintCache{m: map[string]fileFingerprint{}}
}

// get 取某个路径的指纹。nil 接收者安全（返回未命中）。
func (c *FingerprintCache) get(path string) (fileFingerprint, bool) {
	if c == nil {
		return fileFingerprint{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fp, ok := c.m[path]
	return fp, ok
}

// set 记录某个路径的指纹。nil 接收者安全（空操作）。
func (c *FingerprintCache) set(path string, fp fileFingerprint) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]fileFingerprint{}
	}
	c.m[path] = fp
}

// noteHit 记一次「零读盘跳过」。
func (c *FingerprintCache) noteHit() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.hits++
	c.mu.Unlock()
}

// noteMiss 记一次「需要读盘比对」。
func (c *FingerprintCache) noteMiss() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.misses++
	c.mu.Unlock()
}

// Stats 返回命中（零读盘跳过）与未命中（需要读盘比对）次数。nil 接收者返回全 0。
func (c *FingerprintCache) Stats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return int(c.hits), int(c.misses)
}

// Len 返回已记录指纹的文件数。nil 接收者返回 0。
func (c *FingerprintCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// fingerprintOf 计算内容的 sha256 指纹（hex）。
func fingerprintOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// statFingerprint 读取磁盘上文件的 size/mtime，用于判断「是否被外部改动过」。
// 文件不存在时返回零值与 false。
func statFingerprint(path string) (size int64, mtime int64, ok bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	return st.Size(), st.ModTime().UnixNano(), true
}
