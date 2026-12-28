package netdisk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUploadFileSamplePath(t *testing.T) {
	var gotFile []byte
	var mux *http.ServeMux
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	mux = http.NewServeMux()
	mux.HandleFunc("/3.0/sampleinitupload.php", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("form: %v", err)
		}
		if r.Form.Get("userid") != "1001" || r.Form.Get("target") != "U_1_42" || r.Form.Get("filename") != "a.bin" {
			t.Fatalf("unexpected form: %v", r.Form)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "obj/key", "accessid": "LTAI", "host": srv.URL,
			"policy": "cG9s", "signature": "c2ln", "callback": "Y2I=", "expire": 4102444800,
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Fatalf("unexpected OSS request %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("multipart: %v", err)
		}
		f := r.MultipartForm
		if f.Value["key"][0] != "obj/key" || f.Value["OSSAccessKeyId"][0] != "LTAI" || f.Value["success_action_status"][0] != "200" {
			t.Fatalf("unexpected OSS fields: %v", f.Value)
		}
		fh := f.File["file"]
		if len(fh) != 1 || fh[0].Filename != "a.bin" {
			t.Fatalf("unexpected file part: %v", fh)
		}
		fd, _ := fh[0].Open()
		gotFile, _ = io.ReadAll(fd)
		_ = fd.Close()
		_, _ = w.Write([]byte(`{"state":true,"data":{"file_id":"F1","pick_code":"P1","file_size":5,"cid":"42","sha1":"AA"}}`))
	})

	old := uploadAPIBase
	uploadAPIBase = srv.URL
	defer func() { uploadAPIBase = old }()

	p := NewP115()
	res, err := p.UploadFile(context.Background(), "UID=1001; CID=c; SEID=s; KID=k", "42", "a.bin", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if res.FileID != "F1" || res.PickCode != "P1" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if string(gotFile) != "hello" {
		t.Fatalf("uploaded bytes = %q", gotFile)
	}
}

func TestUploadFileRejectsBadRegister(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3.0/sampleinitupload.php":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "o", "accessid": "a", "host": srv.URL,
				"policy": "p", "signature": "s", "callback": "c", "expire": 4102444800,
			})
		default:
			_, _ = w.Write([]byte(`{"state":true,"data":{"file_id":"F1","pick_code":"","file_size":5,"cid":"42"}}`))
		}
	}))
	defer srv.Close()
	old := uploadAPIBase
	uploadAPIBase = srv.URL
	defer func() { uploadAPIBase = old }()

	p := NewP115()
	if _, err := p.UploadFile(context.Background(), "UID=1", "42", "a.bin", strings.NewReader("hello"), 5); err == nil {
		t.Fatal("expected error for empty pick_code")
	}
}
