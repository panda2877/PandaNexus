package netdisk

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestUpload4SignAndTokenVectors(t *testing.T) {
	// 期望值独立用 Python 按协议公式算得（见 docs/tech/br-02-transfer-copy.md 附录）。
	if got, want := upload4Sign("ukey123", "900001", strings.Repeat("A", 40), "U_1_12345"), "84799B1B15188F3C1014195C32134461367AFB82"; got != want {
		t.Fatalf("sig = %s, want %s", got, want)
	}
	if got, want := upload4Token("900001", strings.Repeat("A", 40), "10485760", "", "", 1767000000), "c581e3b68ccc24296570e4f3082d726b"; got != want {
		t.Fatalf("token = %s, want %s", got, want)
	}
}

func TestOSSSignVectors(t *testing.T) {
	date := "Mon, 28 Dec 2026 00:00:00 GMT"
	hdrs := map[string]string{"x-oss-date": date, "x-oss-security-token": "sts"}
	got := ossSign("POST", "fhnfile", "obj/x.bin", "sec", date, "", "", map[string]string{"uploads": "", "sequential": "", "x-oss-enable-sha1": ""}, hdrs)
	if want := "8iFyRomY6oe9cOG4AmFfSpY+H68="; got != want {
		t.Fatalf("initiate sign = %s, want %s", got, want)
	}
	// 与 Python 一致的 md5("hello") 计算。
	h := md5sum([]byte("hello"))
	got2 := ossSign("PUT", "fhnfile", "obj/x.bin", "sec", date, h, "application/octet-stream", map[string]string{"partNumber": "1", "uploadId": "UP1"}, hdrs)
	if want := "+x5nAL+t8sIN28Dbiyhw9F2rqt4="; got2 != want {
		t.Fatalf("put sign = %s, want %s", got2, want)
	}
}

func TestUpload4TicketShape(t *testing.T) {
	tk := upload4Ticket(1767000000)
	if len(tk) != 48 {
		t.Fatalf("ticket len = %d", len(tk))
	}
	if tk[16] != 115 || tk[40] != 1 {
		t.Fatalf("magic bytes wrong: %d %d", tk[16], tk[40])
	}
	if ts := binary.LittleEndian.Uint32(tk[20:24]); ts != 1767000000 {
		t.Fatalf("ts = %d", ts)
	}
}

func TestUpload4EncryptRoundTrip(t *testing.T) {
	for _, plain := range [][]byte{
		[]byte(`{"status":1}`),
		[]byte(`{"status":1,"pickcode":"a"}`),
		[]byte(strings.Repeat("x", 16)),
		[]byte(strings.Repeat("y", 32)),
	} {
		enc, err := upload4EncryptBody(plain)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := aes.NewCipher(upload4Key)
		if len(enc)%aes.BlockSize != 0 {
			t.Fatalf("ciphertext len %d not multiple of 16", len(enc))
		}
		dec := make([]byte, len(enc))
		cipher.NewCBCDecrypter(block, upload4IV).CryptBlocks(dec, enc)
		got := dec
		if len(plain)%aes.BlockSize != 0 {
			pad := int(dec[len(dec)-1])
			if pad < 1 || pad > aes.BlockSize {
				t.Fatalf("bad padding %d", pad)
			}
			got = dec[:len(dec)-pad]
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("roundtrip mismatch: got %q want %q", got, plain)
		}
	}
}

// lz4LiteralBlock 把 data 编码成一个「只有字面量」的合法 LZ4 block（测试用）。
func lz4LiteralBlock(data []byte) []byte {
	var out []byte
	n := len(data)
	token := byte(0)
	switch {
	case n >= 15:
		token = 15 << 4
		out = append(out, token)
		rem := n - 15
		for rem >= 255 {
			out = append(out, 255)
			rem -= 255
		}
		out = append(out, byte(rem))
	default:
		token = byte(n) << 4
		out = append(out, token)
	}
	return append(out, data...)
}

func TestUpload4DecodeResponsePlainAndCompressed(t *testing.T) {
	plainJSON := []byte(`{"status":2,"pickcode":"abc"}`)
	// 明文直通
	if got, err := upload4DecodeResponse(plainJSON); err != nil || !bytes.Equal(got, plainJSON) {
		t.Fatalf("plain: got %q err %v", got, err)
	}
	// 压缩流：2 字节长度 + LZ4 block，再 AES-CBC 加密（补零到 16 倍数）
	block := lz4LiteralBlock(plainJSON)
	stream := make([]byte, 2+len(block))
	binary.LittleEndian.PutUint16(stream[:2], uint16(len(block)))
	copy(stream[2:], block)
	for len(stream)%aes.BlockSize != 0 {
		stream = append(stream, 0)
	}
	key, _ := aes.NewCipher(upload4Key)
	enc := make([]byte, len(stream))
	cipher.NewCBCEncrypter(key, upload4IV).CryptBlocks(enc, stream)
	got, err := upload4DecodeResponse(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !bytes.Equal(got, plainJSON) {
		t.Fatalf("decoded = %q want %q", got, plainJSON)
	}
}

func TestOSSListPartAndCallbackParse(t *testing.T) {
	cb, err := parseUpload4Callback(json.RawMessage(`{"callback":"cb","callback_var":"cv"}`))
	if err != nil || cb.Callback != "cb" || cb.CallbackVar != "cv" {
		t.Fatalf("cb = %+v err %v", cb, err)
	}
	cb2, err := parseUpload4Callback(json.RawMessage(`"{\"callback\":\"cb2\",\"callback_var\":\"cv2\"}"`))
	if err != nil || cb2.Callback != "cb2" {
		t.Fatalf("cb2 = %+v err %v", cb2, err)
	}
}

type memSource struct{ data []byte }

func (m *memSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (m *memSource) Size() int64 { return int64(len(m.data)) }

func TestUploadFileMultipartFlowAndChallenge(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), (9<<20)/16) // 9 MiB → 2 片（8MiB + 1MiB）
	sum := sha1.Sum(payload)
	sha1Hex := strings.ToUpper(hex.EncodeToString(sum[:]))
	partSize := int64(8 << 20)

	var mu sync.Mutex
	var initCalls int
	var signVal string
	challengeSHA := sha1.Sum(payload[:16])
	wantChallenge := strings.ToUpper(hex.EncodeToString(challengeSHA[:]))

	var partNumbers []int
	var gotComplete string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/files/uploadinfo":
			_, _ = w.Write([]byte(`{"state":true,"user_id":"900001","userkey":"ukey123"}`))
		case r.URL.Path == "/4.0/initupload.php":
			body, _ := io.ReadAll(r.Body)
			// 解出明文表单，核对挑战重发时带上了 sign_key/sign_val/token
			form, err := decryptUpload4Form(body)
			if err != nil {
				t.Errorf("decrypt form: %v", err)
				w.WriteHeader(500)
				return
			}
			mu.Lock()
			initCalls++
			call := initCalls
			if call == 2 {
				signVal = form["sign_val"]
				if form["sign_key"] != "sk1" || form["fileid"] != sha1Hex || form["target"] != "U_1_777" {
					t.Errorf("challenge resend form = %v", form)
				}
			} else if form["sig"] != upload4Sign("ukey123", "900001", sha1Hex, "U_1_777") {
				t.Errorf("sig in form = %q", form["sig"])
			}
			mu.Unlock()
			if call == 1 {
				_, _ = w.Write([]byte(`{"status":7,"sign_key":"sk1","sign_check":"0-15"}`))
				return
			}
			cbJSON := `{"callback":"CALLBACK","callback_var":"CALLBACKVAR"}`
			_, _ = w.Write([]byte(`{"status":1,"statuscode":0,"pickcode":"TICKET","bucket":"fhnfile","object":"obj/a.bin","callback":` + cbJSON + `}`))
		case r.URL.Path == "/3.0/gettoken.php":
			_, _ = w.Write([]byte(`{"AccessKeyId":"ak","AccessKeySecret":"sk","SecurityToken":"sts","Expiration":"2099-01-01T00:00:00Z"}`))
		case strings.HasPrefix(r.URL.Path, "/obj/a.bin") && r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><Bucket>fhnfile</Bucket><Key>obj/a.bin</Key><UploadId>UP1</UploadId></InitiateMultipartUploadResult>`))
		case strings.HasPrefix(r.URL.Path, "/obj/a.bin") && r.Method == http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			if r.Header.Get("Authorization") == "" || r.Header.Get("x-oss-security-token") != "sts" {
				t.Errorf("missing oss auth headers")
			}
			mu.Lock()
			partNumbers = append(partNumbers, mustAtoi(r.URL.Query().Get("partNumber")))
			mu.Unlock()
			if len(data) != int(partSize) && len(data) != len(payload)-int(partSize) {
				t.Errorf("part size %d", len(data))
			}
			// 返回与内容 MD5 一致的 ETag（base64 MD5 → 16 字节 hex）
			w.Header().Set("ETag", `"`+strings.ToUpper(hex.EncodeToString(md5Bytes(data)))+`"`)
			w.WriteHeader(200)
		case strings.HasPrefix(r.URL.Path, "/obj/a.bin") && r.Method == http.MethodPost:
			cb := r.Header.Get("x-oss-callback")
			if cb != base64.StdEncoding.EncodeToString([]byte("CALLBACK")) {
				t.Errorf("x-oss-callback = %q", cb)
			}
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotComplete = string(body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"FID1","pick_code":"PC1","sha1":"` + sha1Hex + `","file_size":` + strconv.Itoa(len(payload)) + `,"cid":"777"}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	p := NewP115()
	p.HTTP = srv.Client()
	p.WebBase = srv.URL
	p.UploadBase = srv.URL
	p.OSSBase = srv.URL
	res, err := p.UploadFileMultipart(context.Background(), "UID=900001_R2_1798368389; CID=1", "777", "a.bin", &memSource{data: payload}, UploadMultipartOptions{PartSize: partSize})
	if err != nil {
		t.Fatalf("UploadFileMultipart: %v", err)
	}
	if res.PickCode != "PC1" || res.FileID != "FID1" || res.Size != int64(len(payload)) {
		t.Fatalf("result = %+v", res)
	}
	if initCalls != 2 || signVal != wantChallenge {
		t.Fatalf("challenge: calls=%d signVal=%q want %q", initCalls, signVal, wantChallenge)
	}
	if len(partNumbers) != 2 || partNumbers[0] != 1 || partNumbers[1] != 2 {
		t.Fatalf("parts = %v", partNumbers)
	}
	if !strings.Contains(gotComplete, "<PartNumber>1</PartNumber>") || !strings.Contains(gotComplete, "<PartNumber>2</PartNumber>") {
		t.Fatalf("complete xml = %s", gotComplete)
	}
}

func TestUploadFileMultipartFastRapidUpload(t *testing.T) {
	var gotSig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/uploadinfo":
			_, _ = w.Write([]byte(`{"state":true,"user_id":"900001","userkey":"ukey123"}`))
		case "/4.0/initupload.php":
			body, _ := io.ReadAll(r.Body)
			form, err := decryptUpload4Form(body)
			if err != nil {
				t.Errorf("decrypt: %v", err)
				w.WriteHeader(500)
				return
			}
			gotSig = form["sig"]
			_, _ = w.Write([]byte(`{"status":2,"pickcode":"RAPIDPC"}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	p := NewP115()
	p.HTTP = srv.Client()
	p.WebBase = srv.URL
	p.UploadBase = srv.URL
	data := []byte("hello rapid upload")
	sum := sha1.Sum(data)
	res, err := p.UploadFileMultipart(context.Background(), "UID=900001", "777", "r.bin", &memSource{data: data}, UploadMultipartOptions{})
	if err != nil {
		t.Fatalf("rapid: %v", err)
	}
	if res.PickCode != "RAPIDPC" {
		t.Fatalf("pickcode = %q", res.PickCode)
	}
	if gotSig != upload4Sign("ukey123", "900001", strings.ToUpper(hex.EncodeToString(sum[:])), "U_1_777") {
		t.Fatalf("sig mismatch")
	}
}

// decryptUpload4Form 用同一套 AES 常量解开 initupload 请求体（测试侧断言明文参数）。
func decryptUpload4Form(body []byte) (map[string]string, error) {
	block, err := aes.NewCipher(upload4Key)
	if err != nil {
		return nil, err
	}
	for _, pad := range []bool{true, false} {
		b := body
		if pad {
			b = append(append([]byte(nil), body...), make([]byte, aes.BlockSize)...)
		}
		if len(b)%aes.BlockSize != 0 {
			continue
		}
		dec := make([]byte, len(b))
		cipher.NewCBCDecrypter(block, upload4IV).CryptBlocks(dec, b)
		if pad {
			n := int(dec[len(dec)-1])
			if n >= 1 && n <= aes.BlockSize {
				dec = dec[:len(dec)-n]
			}
		}
		out := map[string]string{}
		ok := true
		for _, kv := range strings.Split(string(dec), "&") {
			if kv == "" {
				continue
			}
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				ok = false
				break
			}
			k, err1 := urlQueryUnescape(parts[0])
			v, err2 := urlQueryUnescape(parts[1])
			if err1 != nil || err2 != nil {
				ok = false
				break
			}
			out[k] = v
		}
		if ok && len(out) > 0 {
			return out, nil
		}
	}
	return nil, io.ErrUnexpectedEOF
}

func urlQueryUnescape(s string) (string, error) {
	s = strings.ReplaceAll(s, "+", " ")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi := fromHex(s[i+1])
			lo := fromHex(s[i+2])
			if hi >= 0 && lo >= 0 {
				b.WriteByte(byte(hi<<4 | lo))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

func fromHex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func md5sum(b []byte) string   { return base64.StdEncoding.EncodeToString(md5Bytes(b)) }
func md5Bytes(b []byte) []byte { s := md5.Sum(b); return s[:] }
func mustAtoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}
