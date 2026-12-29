package netdisk

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 115 正式上传（4.0）协议：秒传预检 initupload + OSS 分片（sequential）+ 回调登记。
// 协议常量与流程对照 cbingb666/115master 的 packages/drive115/src/clients/upload/protocol.ts
// 与 multipart-upload.ts；未对 115 真机验证前不要假定字段完全一致。
// 极简路（≤5GiB，sampleinitupload.php 明文表单）见 p115_upload.go。

// 115 上传协议固定常量（AES-128-CBC key/iv、k_ec 公钥、签名盐）。
var (
	upload4Key    = []byte{251, 26, 25, 214, 82, 245, 170, 247, 188, 101, 29, 15, 105, 191, 66, 47}
	upload4IV     = []byte{105, 191, 66, 47, 73, 150, 5, 80, 160, 173, 68, 236, 52, 70, 203, 76}
	upload4PubKey = []byte{29, 3, 14, 128, 161, 120, 220, 238, 206, 205, 163, 119, 222, 18, 141, 142, 217, 221, 207, 85, 174, 97, 237, 70, 234, 18, 26, 28, 252, 129}
)

const (
	upload4Version = "36.2.28"
	upload4CRCSalt = "^j>WD3Kr?J2gLFjD4W2y@"
	upload4MD5Salt = "Qclm8MGWUv59TnrR0XPg"
	// upload4MinPart 是 115master 推荐的分片下限（OSS 硬下限 100KB；8MiB 减少请求数）。
	upload4MinPart = int64(8) << 20
	// upload4MaxParts 是 OSS 单次分片上传的分片数上限。
	upload4MaxParts = int64(10000)
)

// ossEndpoint 是 115 上传落地的阿里云 OSS 域名（测试可替换）。
var (
	ossEndpoint = "oss-cn-shenzhen.aliyuncs.com"
	ossScheme   = "https"
)

// FileSource 是 4.0 分片/秒传上传所需的随机可读文件源（本地落盘文件或内存）。
type FileSource interface {
	io.ReaderAt
	Size() int64
}

// LocalFileSource 把本地文件包装成 FileSource（>5GiB 落盘上传用）。
type LocalFileSource struct {
	f    *os.File
	size int64
}

// OpenFileSource 打开本地文件作为上传源。
func OpenFileSource(path string) (*LocalFileSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &LocalFileSource{f: f, size: st.Size()}, nil
}

// ReadAt 实现 io.ReaderAt。
func (s *LocalFileSource) ReadAt(p []byte, off int64) (int, error) { return s.f.ReadAt(p, off) }

// Size 返回文件字节数。
func (s *LocalFileSource) Size() int64 { return s.size }

// Close 关闭底层文件。
func (s *LocalFileSource) Close() error { return s.f.Close() }

// UploadMultipartOptions 是 4.0 分片上传参数。
type UploadMultipartOptions struct {
	// PartSize 是分片大小（字节）；0 则取 max(8MiB, ceil(size/10000))。
	PartSize int64
	// OnProgress 每传完一片回调（uploaded 为已传片数，total 为总片数）。
	OnProgress func(uploaded, total int)
}

type upload4Callback struct {
	Callback    string `json:"callback"`
	CallbackVar string `json:"callback_var"`
}

type upload4InitResp struct {
	Status     int             `json:"status"`
	StatusCode int             `json:"statuscode"`
	StatusMsg  string          `json:"statusmsg"`
	PickCode   string          `json:"pickcode"`
	SignKey    string          `json:"sign_key"`
	SignCheck  string          `json:"sign_check"`
	Target     string          `json:"target"`
	Bucket     string          `json:"bucket"`
	Object     string          `json:"object"`
	Callback   json.RawMessage `json:"callback"`
	Error      string          `json:"error"`
}

// uploadInfo 是 /files/uploadinfo 返回的账号上传签名信息。
type uploadInfo struct {
	State   bool   `json:"state"`
	UserID  any    `json:"user_id"`
	UserKey string `json:"userkey"`
	Message string `json:"message"`
}

// UploadFileMultipart 用 115 正式上传协议（4.0 秒传预检 + OSS 分片）上传一个文件。
//
// 流程：
//  1. 流式计算整文件 SHA-1；GET /files/uploadinfo 取 userkey；
//  2. POST /4.0/initupload.php（AES-128-CBC + k_ec ticket）：status 2=秒传命中直接完成；
//     status 7=区间 SHA-1 挑战（读本地区间重发）；status 1=需真上传（拿 bucket/object/callback）；
//  3. GET /3.0/gettoken.php 取 OSS STS → OSS InitiateMultipartUpload（sequential + enable-sha1）
//     → 串行 UploadPart（每片 8MiB+，ETag=片 MD5）→ CompleteMultipartUpload（带 115 回调）；
//  4. 校验回调登记结果（file_id/pick_code/sha1/file_size/cid）。
func (p *P115) UploadFileMultipart(ctx context.Context, cookie, cid, name string, src FileSource, opts UploadMultipartOptions) (*UploadResult, error) {
	if cid == "" {
		return nil, errors.New("netdisk: 上传目标目录 cid 为空")
	}
	if src == nil || src.Size() <= 0 {
		return nil, errors.New("netdisk: 上传文件大小非法")
	}
	uid := normalizeP115UID(cookieValue(cookie, "UID"))
	if uid == "" {
		return nil, errors.New("netdisk: cookie 缺少 UID")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("netdisk: 上传文件名称为空")
	}
	size := src.Size()
	sha1Hex, err := sha1OfSource(src)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 计算文件 SHA-1 失败: %w", err)
	}
	info, err := p.uploadAccount(ctx, cookie)
	if err != nil {
		return nil, err
	}
	if info.UserID != nil && anyString(info.UserID) != "" && normalizeP115UID(anyString(info.UserID)) != uid {
		return nil, fmt.Errorf("netdisk: 115 上传账号已变化（cookie UID=%q，uploadinfo user_id=%q），请重新绑定", uid, anyString(info.UserID))
	}
	if info.UserKey == "" {
		return nil, errors.New("netdisk: 115 上传信息缺少 userkey")
	}
	target := "U_1_" + cid
	signKey, signVal := "", ""
	var init *upload4InitResp
	for attempt := 0; ; attempt++ {
		init, err = p.upload4Init(ctx, cookie, uid, info.UserKey, name, size, sha1Hex, target, signKey, signVal)
		if err != nil {
			return nil, err
		}
		if init.Status == 2 {
			if init.PickCode == "" {
				return nil, errors.New("netdisk: 115 秒传命中但缺少 pickcode")
			}
			return &UploadResult{PickCode: init.PickCode, SHA1: sha1Hex, Size: size}, nil
		}
		if init.Status == 7 {
			if attempt > 0 {
				return nil, fmt.Errorf("netdisk: 115 上传摘要挑战重复失败: %s", init.StatusMsg)
			}
			if init.SignKey == "" {
				return nil, errors.New("netdisk: 115 上传摘要挑战缺少 sign_key")
			}
			signVal, err = sha1OfRange(src, init.SignCheck)
			if err != nil {
				return nil, err
			}
			signKey = init.SignKey
			continue
		}
		if init.Status == 1 {
			break
		}
		return nil, fmt.Errorf("netdisk: 115 上传初始化失败 status=%d statuscode=%d msg=%q", init.Status, init.StatusCode, firstNonEmpty(init.StatusMsg, init.Error))
	}
	cb, err := parseUpload4Callback(init.Callback)
	if err != nil {
		return nil, err
	}
	if init.PickCode == "" || init.Bucket == "" || init.Object == "" || cb.Callback == "" {
		return nil, fmt.Errorf("netdisk: 115 上传初始化响应缺少字段（pickcode/bucket/object/callback）")
	}
	tok, err := p.getOSSToken(ctx, cookie)
	if err != nil {
		return nil, err
	}
	partSize := opts.PartSize
	if partSize <= 0 {
		partSize = (size + upload4MaxParts - 1) / upload4MaxParts
		if partSize < upload4MinPart {
			partSize = upload4MinPart
		}
	}
	if partSize < 100<<10 {
		partSize = 100 << 10
	}
	totalParts := int((size + partSize - 1) / partSize)

	uploadID, err := p.ossInitiateMultipart(ctx, tok, init.Bucket, init.Object)
	if err != nil {
		return nil, err
	}
	abort := func() {
		_ = p.ossAbortMultipart(context.Background(), tok, init.Bucket, init.Object, uploadID)
	}
	parts := make([]ossPartRef, 0, totalParts)
	for n := 1; n <= totalParts; n++ {
		off := int64(n-1) * partSize
		length := partSize
		if off+length > size {
			length = size - off
		}
		data := make([]byte, length)
		if _, rerr := readFullAt(src, data, off); rerr != nil {
			abort()
			return nil, fmt.Errorf("netdisk: 读取上传分片 %d 失败: %w", n, rerr)
		}
		etag, perr := p.ossUploadPartRetry(ctx, cookie, &tok, init.Bucket, init.Object, uploadID, n, data)
		if perr != nil {
			abort()
			return nil, perr
		}
		parts = append(parts, ossPartRef{Number: n, ETag: etag})
		if opts.OnProgress != nil {
			opts.OnProgress(n, totalParts)
		}
	}
	res, cerr := p.ossCompleteMultipart(ctx, cookie, &tok, init.Bucket, init.Object, uploadID, cb, parts, cid, sha1Hex, size)
	if cerr != nil {
		// 合并响应丢失/超时：用 SHA-1 定向搜索兜底核对（避免误判失败重复上传）。
		if conf, ferr := p.confirmUploadedBySHA1(ctx, cookie, cid, name, sha1Hex, size); ferr == nil && conf != nil {
			return conf, nil
		}
		return nil, cerr
	}
	return res, nil
}

// normalizeP115UID 把 cookie 里的 UID 归一为纯数字部分。
// cookie 的 UID 可能带后缀（如 `594267360_R2_1798368389`），而 uploadinfo 的 user_id
// 与 4.0 协议的 sig/token 计算用的是纯数字 UID；极简路径 sampleinitupload 接受带后缀原值。
func normalizeP115UID(uid string) string {
	uid = strings.TrimSpace(uid)
	if i := strings.Index(uid, "_"); i > 0 {
		return uid[:i]
	}
	return uid
}

// sha1OfSource 流式计算 FileSource 的整文件 SHA-1（大写 hex）。
func sha1OfSource(src FileSource) (string, error) {
	h := sha1.New()
	buf := make([]byte, 1<<20)
	total := src.Size()
	for off := int64(0); off < total; {
		n := int64(len(buf))
		if off+n > total {
			n = total - off
		}
		if _, err := readFullAt(src, buf[:n], off); err != nil {
			return "", err
		}
		h.Write(buf[:n])
		off += n
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

// readFullAt 用 io.ReaderAt 读满 p（处理短读）。
func readFullAt(src io.ReaderAt, p []byte, off int64) (int, error) {
	done := 0
	for done < len(p) {
		n, err := src.ReadAt(p[done:], off+int64(done))
		done += n
		if err != nil {
			if errors.Is(err, io.EOF) && done == len(p) {
				return done, nil
			}
			return done, err
		}
		if n == 0 {
			return done, io.ErrUnexpectedEOF
		}
	}
	return done, nil
}

// sha1OfRange 计算 "start-end" 闭区间字节的 SHA-1（大写 hex，115 摘要挑战用）。
func sha1OfRange(src FileSource, signCheck string) (string, error) {
	m := regexp.MustCompile(`^(\d+)-(\d+)$`).FindStringSubmatch(strings.TrimSpace(signCheck))
	if m == nil {
		return "", fmt.Errorf("netdisk: 115 摘要挑战区间无效: %q", signCheck)
	}
	start, _ := strconv.ParseInt(m[1], 10, 64)
	end, _ := strconv.ParseInt(m[2], 10, 64)
	if start < 0 || end < start || end >= src.Size() {
		return "", fmt.Errorf("netdisk: 115 摘要挑战区间越界: %s (size=%d)", signCheck, src.Size())
	}
	buf := make([]byte, end-start+1)
	if _, err := readFullAt(src, buf, start); err != nil {
		return "", fmt.Errorf("netdisk: 读取摘要挑战区间失败: %w", err)
	}
	sum := sha1.Sum(buf)
	return strings.ToUpper(hex.EncodeToString(sum[:])), nil
}

// uploadAccount 取 115 上传签名信息（userid/userkey）。
func (p *P115) uploadAccount(ctx context.Context, cookie string) (*uploadInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.webBase()+"/files/uploadinfo", nil)
	if err != nil {
		return nil, err
	}
	p.setWebHeaders(req, cookie, "")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传信息请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("netdisk: 115 上传信息 HTTP %d", resp.StatusCode)
	}
	var info uploadInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传信息解析失败: %w", err)
	}
	if !info.State || info.UserKey == "" {
		return nil, &ErrP115API{Msg: "取上传信息失败: " + firstNonEmpty(info.Message, truncate(string(body), 200))}
	}
	return &info, nil
}

// upload4Init 调 4.0 initupload.php（AES-128-CBC 表单 + k_ec ticket），返回明文/解压后的 JSON。
func (p *P115) uploadBase() string {
	if p.UploadBase != "" {
		return p.UploadBase
	}
	return uploadAPIBase
}

// ossRequestBase 返回对象对应的 OSS base URL（测试时可用 OSSBase 覆盖）。
func (p *P115) ossRequestBase(bucket string) string {
	if p.OSSBase != "" {
		return strings.TrimRight(p.OSSBase, "/")
	}
	return ossScheme + "://" + bucket + "." + ossEndpoint
}

func (p *P115) upload4Init(ctx context.Context, cookie, userid, userkey, name string, size int64, fileid, target, signKey, signVal string) (*upload4InitResp, error) {
	ts := time.Now().Unix()
	fields := map[string]string{
		"appid":      "0",
		"appversion": upload4Version,
		"topupload":  "true",
		"filename":   name,
		"filesize":   strconv.FormatInt(size, 10),
		"fileid":     fileid,
		"target":     target,
		"userid":     userid,
		"t":          strconv.FormatInt(ts, 10),
		"sign_key":   signKey,
		"sign_val":   signVal,
		"sig":        upload4Sign(userkey, userid, fileid, target),
		"token":      upload4Token(userid, fileid, strconv.FormatInt(size, 10), signKey, signVal, ts),
	}
	// 与协议一致：空值参数不参与（sign_key/sign_val 首次为空时省略）。
	q := url.Values{}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v := fields[k]; v != "" {
			q.Set(k, v)
		}
	}
	plain := []byte(q.Encode())
	body, err := upload4EncryptBody(plain)
	if err != nil {
		return nil, err
	}
	ticket := upload4Ticket(ts)
	u := p.uploadBase() + "/4.0/initupload.php?k_ec=" + url.QueryEscape(base64.StdEncoding.EncodeToString(ticket))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p.setWebHeaders(req, cookie, uploadUA)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传初始化请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("netdisk: 115 上传初始化 HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	plain, err = upload4DecodeResponse(raw)
	if err != nil {
		return nil, err
	}
	var out upload4InitResp
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传初始化响应解析失败: %w (%s)", err, truncate(string(plain), 200))
	}
	return &out, nil
}

// upload4Sign 计算 initupload 的 sig 字段：
// UPPER(SHA1(userkey + LOWER(HEX(SHA1(userid+fileid+target+"0"))) + "000000"))。
func upload4Sign(userkey, userid, fileid, target string) string {
	inner := sha1.Sum([]byte(userid + fileid + target + "0"))
	h := sha1.Sum([]byte(userkey + strings.ToLower(hex.EncodeToString(inner[:])) + "000000"))
	return strings.ToUpper(hex.EncodeToString(h[:]))
}

// upload4Token 计算 initupload 的 token 字段：
// LOWER(HEX(MD5("Qclm8MGWUv59TnrR0XPg"+fileid+filesize+sign_key+sign_val+userid+t+LOWER(HEX(MD5(userid)))+appversion)))。
func upload4Token(userid, fileid, filesize, signKey, signVal string, ts int64) string {
	uidMD5 := md5.Sum([]byte(userid))
	s := upload4MD5Salt + fileid + filesize + signKey + signVal + userid + strconv.FormatInt(ts, 10) + strings.ToLower(hex.EncodeToString(uidMD5[:])) + upload4Version
	sum := md5.Sum([]byte(s))
	return strings.ToLower(hex.EncodeToString(sum[:]))
}

// upload4Ticket 构造 48 字节 k_ec ticket（ECDH 公钥片段 + 时间戳 + CRC32 校验）。
func upload4Ticket(ts int64) []byte {
	ticket := make([]byte, 48)
	copy(ticket[0:15], upload4PubKey[0:15])
	ticket[16] = 115
	binary.LittleEndian.PutUint32(ticket[20:24], uint32(ts))
	copy(ticket[24:39], upload4PubKey[15:30])
	ticket[40] = 1
	crc := crc32.NewIEEE()
	crc.Write([]byte(upload4CRCSalt))
	crc.Write(ticket[:44])
	binary.LittleEndian.PutUint32(ticket[44:48], crc.Sum32())
	return ticket
}

// upload4EncryptBody 用 AES-128-CBC（PKCS#7）加密表单明文；
// 明文长度恰为 16 倍数时去掉末尾填充块（协议 quirk，与参考实现一致）。
func upload4EncryptBody(plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(upload4Key)
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, upload4IV).CryptBlocks(out, padded)
	if len(plain)%aes.BlockSize == 0 {
		out = out[:len(out)-aes.BlockSize]
	}
	return out, nil
}

// upload4DecodeResponse 解码 4.0 initupload 响应：首字节 '{' 为明文 JSON；
// 否则 AES-128-CBC 解密 + 连续 LZ4 块（每块前 2 字节小端长度）解压后拼成 JSON。
func upload4DecodeResponse(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("netdisk: 115 上传初始化响应为空")
	}
	if raw[0] == '{' {
		return raw, nil
	}
	n := len(raw) - len(raw)%aes.BlockSize
	if n == 0 {
		return nil, errors.New("netdisk: 115 上传初始化响应为空")
	}
	block, err := aes.NewCipher(upload4Key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, n)
	cipher.NewCBCDecrypter(block, upload4IV).CryptBlocks(plain, raw[:n])
	out, err := lz4BlockStreamDecode(plain)
	if err != nil {
		return nil, fmt.Errorf("netdisk: 115 上传初始化响应解压失败: %w", err)
	}
	return out, nil
}

// lz4BlockStreamDecode 解压 115 的「长度前缀 + LZ4 block」流（对照 protocol.ts 的 decode）。
func lz4BlockStreamDecode(plain []byte) ([]byte, error) {
	var output []byte
	cursor := 0
	for cursor+2 < len(plain) {
		length := int(plain[cursor]) | int(plain[cursor+1])<<8
		cursor += 2
		if length == 0 {
			break
		}
		end := cursor + length
		if end > len(plain) {
			break // 末尾填充不是压缩块
		}
		block := make([]byte, 0, length*4)
		read := func() (byte, error) {
			if cursor >= end {
				return 0, errors.New("压缩块不完整")
			}
			b := plain[cursor]
			cursor++
			return b, nil
		}
		extend := func(initial int) (int, error) {
			size := initial
			if initial == 15 {
				b := byte(255)
				for b == 255 {
					var err error
					b, err = read()
					if err != nil {
						return 0, err
					}
					size += int(b)
				}
			}
			return size, nil
		}
		for cursor < end {
			token, err := read()
			if err != nil {
				return nil, err
			}
			literals, err := extend(int(token >> 4))
			if err != nil {
				return nil, err
			}
			if len(block)+literals > 8192 {
				return nil, errors.New("压缩块过大")
			}
			for i := 0; i < literals; i++ {
				b, err := read()
				if err != nil {
					return nil, err
				}
				block = append(block, b)
			}
			if cursor == end {
				break
			}
			b1, err := read()
			if err != nil {
				return nil, err
			}
			b2, err := read()
			if err != nil {
				return nil, err
			}
			distance := int(b1) | int(b2)<<8
			count, err := extend(int(token & 15))
			if err != nil {
				return nil, err
			}
			count += 4
			if distance == 0 || distance > len(block) || len(block)+count > 8192 {
				return nil, errors.New("压缩块无效")
			}
			for i := 0; i < count; i++ {
				block = append(block, block[len(block)-distance])
			}
		}
		output = append(output, block...)
		if len(output) > 1<<20 {
			return nil, errors.New("上传初始化响应过大")
		}
	}
	return output, nil
}

// parseUpload4Callback 解析 initupload 返回的 callback（对象或 JSON 字符串里的对象）。
func parseUpload4Callback(raw json.RawMessage) (*upload4Callback, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return &upload4Callback{}, nil
	}
	var cb upload4Callback
	if err := json.Unmarshal(raw, &cb); err == nil && (cb.Callback != "" || cb.CallbackVar != "") {
		return &cb, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if err := json.Unmarshal([]byte(s), &cb); err == nil {
			return &cb, nil
		}
	}
	return nil, fmt.Errorf("netdisk: 115 上传回调字段解析失败: %s", truncate(string(raw), 200))
}

// ossToken 是 /3.0/gettoken.php 返回的 OSS STS 临时凭证。
type ossToken struct {
	AccessKeyID     string `json:"AccessKeyId"`
	AccessKeySecret string `json:"AccessKeySecret"`
	SecurityToken   string `json:"SecurityToken"`
	Expiration      string `json:"Expiration"`
}

func (t ossToken) validFor(d time.Duration) bool {
	if t.Expiration == "" {
		return true
	}
	exp, err := time.Parse(time.RFC3339, t.Expiration)
	if err != nil {
		exp, err = time.Parse("2006-01-02T15:04:05Z", t.Expiration)
		if err != nil {
			return true
		}
	}
	return time.Now().Add(d).Before(exp)
}

// getOSSToken 取 OSS STS 临时凭证（约 1h 有效）。
func (p *P115) getOSSToken(ctx context.Context, cookie string) (ossToken, error) {
	var tok ossToken
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.uploadBase()+"/3.0/gettoken.php", nil)
	if err != nil {
		return tok, err
	}
	p.setWebHeaders(req, cookie, uploadUA)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return tok, fmt.Errorf("netdisk: 取 OSS 上传凭证失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return tok, fmt.Errorf("netdisk: 取 OSS 上传凭证 HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return tok, fmt.Errorf("netdisk: 取 OSS 上传凭证解析失败: %w", err)
	}
	if tok.AccessKeyID == "" || tok.AccessKeySecret == "" || tok.SecurityToken == "" {
		return tok, fmt.Errorf("netdisk: 取 OSS 上传凭证缺字段: %s", truncate(string(body), 200))
	}
	return tok, nil
}

// ossSign 计算阿里云 OSS REST API v1 签名（HMAC-SHA1）。
// canonicalResource 含除 part-number-marker 外的全部 query 参数（空值写成裸 key），按 key 排序。
func ossSign(method, bucket, object, secret, date, contentMD5, contentType string, params map[string]string, ossHeaders map[string]string) string {
	names := make([]string, 0, len(ossHeaders))
	for k := range ossHeaders {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	canonHeaders := make([]string, 0, len(names))
	for _, k := range names {
		canonHeaders = append(canonHeaders, k+":"+strings.TrimSpace(ossHeaders[k]))
	}
	pnames := make([]string, 0, len(params))
	for k := range params {
		if k == "part-number-marker" {
			continue
		}
		pnames = append(pnames, k)
	}
	sort.Strings(pnames)
	qparts := make([]string, 0, len(pnames))
	for _, k := range pnames {
		if v := params[k]; v != "" {
			qparts = append(qparts, k+"="+v)
		} else {
			qparts = append(qparts, k)
		}
	}
	resource := "/" + bucket + "/" + object
	if len(qparts) > 0 {
		resource += "?" + strings.Join(qparts, "&")
	}
	toSign := method + "\n" + contentMD5 + "\n" + contentType + "\n" + date + "\n" + strings.Join(canonHeaders, "\n") + "\n" + resource
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(toSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// ossRequest 发一次带签名的 OSS 请求；返回 body 由调用方关闭。
func (p *P115) ossRequest(ctx context.Context, tok ossToken, method, bucket, object string, params map[string]string, body io.Reader, bodyLen int64, contentMD5, contentType string, extraHeaders map[string]string) (*http.Response, error) {
	segs := strings.Split(object, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	u := p.ossRequestBase(bucket) + "/" + strings.Join(segs, "/")
	if len(params) > 0 {
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(params[k]))
		}
		u += "?" + strings.Join(parts, "&")
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	ossHeaders := map[string]string{
		"x-oss-date":           date,
		"x-oss-security-token": tok.SecurityToken,
	}
	for k, v := range extraHeaders {
		if strings.HasPrefix(strings.ToLower(k), "x-oss-") {
			ossHeaders[strings.ToLower(k)] = v
		}
	}
	sig := ossSign(method, bucket, object, tok.AccessKeySecret, date, contentMD5, contentType, params, ossHeaders)
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if bodyLen >= 0 && body != nil {
		req.ContentLength = bodyLen
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if contentMD5 != "" {
		req.Header.Set("Content-MD5", contentMD5)
	}
	req.Header.Set("x-oss-date", date)
	req.Header.Set("x-oss-security-token", tok.SecurityToken)
	for k, v := range extraHeaders {
		if !strings.HasPrefix(strings.ToLower(k), "x-oss-") {
			req.Header.Set(k, v)
		} else {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Authorization", "OSS "+tok.AccessKeyID+":"+sig)
	req.Header.Set("User-Agent", uploadUA)
	return p.HTTP.Do(req)
}

var uploadIDRe = regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`)

// ossInitiateMultipart 建 OSS 分片会话（sequential 必须开、x-oss-enable-sha1 让 OSS 合并时算整文件 SHA-1 供 115 回调）。
func (p *P115) ossInitiateMultipart(ctx context.Context, tok ossToken, bucket, object string) (string, error) {
	params := map[string]string{"uploads": "", "sequential": "", "x-oss-enable-sha1": ""}
	resp, err := p.ossRequest(ctx, tok, http.MethodPost, bucket, object, params, nil, -1, "", "", nil)
	if err != nil {
		return "", fmt.Errorf("netdisk: OSS 建立分片会话失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("netdisk: OSS 建立分片会话 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	m := uploadIDRe.FindSubmatch(body)
	if m == nil {
		return "", fmt.Errorf("netdisk: OSS 建立分片会话缺少 UploadId: %s", truncate(string(body), 200))
	}
	return string(m[1]), nil
}

// ossUploadPartRetry 上传单片（带 STS 过期刷新与最多 2 次重试）。
func (p *P115) ossUploadPartRetry(ctx context.Context, cookie string, tok *ossToken, bucket, object, uploadID string, n int, data []byte) (string, error) {
	sum := md5.Sum(data)
	md5b64 := base64.StdEncoding.EncodeToString(sum[:])
	params := map[string]string{"partNumber": strconv.Itoa(n), "uploadId": uploadID}
	var lastErr error
	for attempt := 0; attempt <= 2; attempt++ {
		if !tok.validFor(time.Minute) {
			if nt, err := p.getOSSToken(ctx, cookie); err == nil {
				*tok = nt
			}
		}
		resp, err := p.ossRequest(ctx, *tok, http.MethodPut, bucket, object, params, bytes.NewReader(data), int64(len(data)), md5b64, "application/octet-stream", nil)
		if err != nil {
			lastErr = fmt.Errorf("netdisk: OSS 上传分片 %d 失败: %w", n, err)
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				etag := resp.Header.Get("ETag")
				if etag == "" {
					if found, ferr := p.ossListPart(ctx, *tok, bucket, object, uploadID, n); ferr == nil && found != "" {
						return found, nil
					}
					return "", fmt.Errorf("netdisk: OSS 分片 %d 响应缺少 ETag", n)
				}
				return etag, nil
			}
			lastErr = fmt.Errorf("netdisk: OSS 上传分片 %d HTTP %d: %s", n, resp.StatusCode, truncate(string(body), 200))
			if !strings.Contains(string(body), "SecurityTokenExpired") && !strings.Contains(string(body), "ExpiredToken") && resp.StatusCode < 500 {
				return "", lastErr
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond << attempt):
		}
	}
	return "", lastErr
}

// ossListPart 用 ListParts 查单个分片（PUT 响应缺 ETag 时兜底核对）。
func (p *P115) ossListPart(ctx context.Context, tok ossToken, bucket, object, uploadID string, n int) (string, error) {
	params := map[string]string{"uploadId": uploadID, "part-number-marker": strconv.Itoa(n - 1)}
	resp, err := p.ossRequest(ctx, tok, http.MethodGet, bucket, object, params, nil, -1, "", "", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("netdisk: OSS ListParts HTTP %d", resp.StatusCode)
	}
	for _, m := range regexp.MustCompile(`<Part>([\s\S]*?)</Part>`).FindAllSubmatch(body, -1) {
		part := string(m[1])
		pn := regexp.MustCompile(`<PartNumber>(\d+)</PartNumber>`).FindStringSubmatch(part)
		if len(pn) < 2 || pn[1] != strconv.Itoa(n) {
			continue
		}
		et := regexp.MustCompile(`<ETag>([^<]+)</ETag>`).FindStringSubmatch(part)
		if len(et) >= 2 {
			return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(et[1], "&quot;", `"`), "&amp;", "&")), nil
		}
	}
	return "", nil
}

type ossPartRef struct {
	Number int
	ETag   string
}

// ossCompleteMultipart 合并分片并携带 115 回调登记，校验回调 JSON 的登记结果。
func (p *P115) ossCompleteMultipart(ctx context.Context, cookie string, tok *ossToken, bucket, object, uploadID string, cb *upload4Callback, parts []ossPartRef, cid, sha1Hex string, size int64) (*UploadResult, error) {
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	var b strings.Builder
	b.WriteString("<CompleteMultipartUpload>")
	for _, pt := range parts {
		et := strings.ReplaceAll(pt.ETag, "&", "&amp;")
		et = strings.ReplaceAll(et, "<", "&lt;")
		fmt.Fprintf(&b, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", pt.Number, et)
	}
	b.WriteString("</CompleteMultipartUpload>")
	xmlBody := b.String()
	extra := map[string]string{
		"x-oss-callback":     base64.StdEncoding.EncodeToString([]byte(cb.Callback)),
		"x-oss-callback-var": base64.StdEncoding.EncodeToString([]byte(cb.CallbackVar)),
	}
	params := map[string]string{"uploadId": uploadID}
	if !tok.validFor(time.Minute) {
		if nt, err := p.getOSSToken(ctx, cookie); err == nil {
			*tok = nt
		}
	}
	resp, err := p.ossRequest(ctx, *tok, http.MethodPost, bucket, object, params, strings.NewReader(xmlBody), int64(len(xmlBody)), "", "application/xml", extra)
	if err != nil {
		return nil, fmt.Errorf("netdisk: OSS 合并分片失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("netdisk: OSS 合并分片 HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	res, perr := parseUploadResult(raw, cid, size)
	if perr != nil {
		return nil, perr
	}
	if res.SHA1 == "" || !strings.EqualFold(res.SHA1, sha1Hex) {
		return nil, fmt.Errorf("netdisk: 115 上传登记 SHA-1 不一致: got %q want %s", res.SHA1, sha1Hex)
	}
	return res, nil
}

// ossAbortMultipart 尽力取消 OSS 分片会话（失败不报错）。
func (p *P115) ossAbortMultipart(ctx context.Context, tok ossToken, bucket, object, uploadID string) error {
	params := map[string]string{"uploadId": uploadID}
	resp, err := p.ossRequest(ctx, tok, http.MethodDelete, bucket, object, params, nil, -1, "", "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}

// confirmUploadedBySHA1 在合并响应丢失时用 webapi 搜索按 SHA-1 定向核对已登记文件。
func (p *P115) confirmUploadedBySHA1(ctx context.Context, cookie, cid, name, sha1Hex string, size int64) (*UploadResult, error) {
	const page = 100
	for offset := 0; offset < 10000; offset += page {
		q := url.Values{
			"aid": {"1"}, "cid": {cid}, "search_value": {sha1Hex},
			"offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(page)},
			"type": {"0"}, "show_dir": {"0"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.webBase()+"/files/search?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		p.setWebHeaders(req, cookie, "")
		resp, err := p.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("netdisk: 搜索已登记文件 HTTP %d", resp.StatusCode)
		}
		var env struct {
			State bool `json:"state"`
			Count int  `json:"count"`
			Data  []struct {
				FID  string      `json:"fid"`
				CID  any         `json:"cid"`
				Name string      `json:"n"`
				PC   string      `json:"pc"`
				SHA  string      `json:"sha"`
				Size json.Number `json:"s"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, err
		}
		if !env.State || len(env.Data) == 0 {
			return nil, nil
		}
		var matches []string
		for _, it := range env.Data {
			if it.PC == "" || anyString(it.CID) != cid || !strings.EqualFold(it.SHA, sha1Hex) {
				continue
			}
			n, _ := it.Size.Int64()
			if n != size {
				continue
			}
			matches = append(matches, it.PC)
			if it.Name == name {
				return &UploadResult{PickCode: it.PC, SHA1: sha1Hex, Size: size}, nil
			}
		}
		if len(env.Data) < page {
			if len(matches) == 1 {
				return &UploadResult{PickCode: matches[0], SHA1: sha1Hex, Size: size}, nil
			}
			return nil, nil
		}
	}
	return nil, errors.New("netdisk: 上传结果搜索超出上限，未确认")
}
