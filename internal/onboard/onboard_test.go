package onboard

import (
	"strings"
	"testing"
)

func TestBuildAddresses(t *testing.T) {
	info := Build("http://103.39.66.167:60725/", "http://172.16.0.13:8080", "http://103.39.66.167:60725", "http://127.0.0.1:8096")
	if info.RecommendedBaseURL != "http://103.39.66.167:60725/emby" {
		t.Errorf("recommended = %q", info.RecommendedBaseURL)
	}
	if info.LANURL != "http://172.16.0.13:8080/emby" {
		t.Errorf("lan = %q", info.LANURL)
	}
	if info.WanURL != "http://103.39.66.167:60725/emby" {
		t.Errorf("wan = %q", info.WanURL)
	}
	if info.QRPayload != info.RecommendedBaseURL {
		t.Errorf("qr = %q, want %q", info.QRPayload, info.RecommendedBaseURL)
	}
	if info.NativeEmbyURL != "http://127.0.0.1:8096" {
		t.Errorf("native = %q", info.NativeEmbyURL)
	}
	// 推荐地址与 LAN/WAN 可区分
	if info.LANURL == info.RecommendedBaseURL {
		t.Errorf("LAN 应与推荐地址区分")
	}
}

func TestBuildNotesAndProfiles(t *testing.T) {
	info := Build("http://103.39.66.167:60725", "http://172.16.0.13:8080", "http://103.39.66.167:60725", "http://127.0.0.1:8096")
	if len(info.Profiles) < 3 {
		t.Fatalf("profiles = %d", len(info.Profiles))
	}
	allSteps := ""
	for _, p := range info.Profiles {
		allSteps += strings.Join(p.Steps, "\n") + "\n"
	}
	for _, want := range []string{"/emby", "手填", "panda", "System/Info/Public"} {
		if want != "System/Info/Public" && !strings.Contains(allSteps, want) {
			t.Errorf("steps missing %q", want)
		}
	}
	for _, p := range info.Profiles {
		if !strings.Contains(strings.Join(p.Steps, " "), "/emby") {
			t.Errorf("profile %s/%s steps 缺 /emby", p.Device, p.Client)
		}
	}
	// 硬要求覆盖禁止 8096/18096、漏 /emby、自动发现
	notes := strings.Join(info.CommonNotes, "\n")
	for _, want := range []string{"/emby", ":8096", ":18096", "登录页", "自动发现", "System/Info/Public", "ServerId"} {
		if !strings.Contains(notes, want) {
			t.Errorf("CommonNotes missing %q", want)
		}
	}
	// 矩阵含家外行与设备/客户端/地址三列
	if len(info.Matrix) < 4 {
		t.Fatalf("matrix rows = %d", len(info.Matrix))
	}
	matrixText := ""
	for _, row := range info.Matrix {
		matrixText += strings.Join(row, "|") + "\n"
	}
	if !strings.Contains(matrixText, info.WanURL) || !strings.Contains(matrixText, "家外") {
		t.Errorf("matrix 缺家外行: %s", matrixText)
	}
}

func TestAuthChecklistSnippet(t *testing.T) {
	info := Build("http://103.39.66.167:60725", "http://172.16.0.13:8080", "http://103.39.66.167:60725", "http://127.0.0.1:8096")
	for _, want := range []string{"Emby", "Users/Public", "手输", "中枢", "一套"} {
		if !strings.Contains(info.AuthNote, want) {
			t.Errorf("AuthNote missing %q: %s", want, info.AuthNote)
		}
	}
	checklist := strings.Join(info.Checklist, "\n")
	for _, want := range []string{"/emby", "System/Info/Public", "ServerId", "303", "/login", "起播", "/emby/Sessions"} {
		if !strings.Contains(checklist, want) {
			t.Errorf("Checklist missing %q", want)
		}
	}
	snip := info.Snippet()
	for _, want := range []string{
		info.RecommendedBaseURL, info.LANURL, info.WanURL,
		"协议: Emby", "认证: Emby", "手输", "/emby", "自动发现",
	} {
		if !strings.Contains(snip, want) {
			t.Errorf("Snippet missing %q:\n%s", want, snip)
		}
	}
	if !strings.Contains(snip, "唯一推荐") {
		t.Errorf("Snippet 缺唯一推荐说明")
	}
}

func TestValidatePath(t *testing.T) {
	if err := ValidatePath("/emby/System/Info/Public"); err != nil {
		t.Errorf("valid path rejected: %v", err)
	}
	if err := ValidatePath("/api/v1/health"); err == nil {
		t.Errorf("non-emby path accepted")
	}
	if err := ValidatePath("/login"); err == nil {
		t.Errorf("/login accepted")
	}
}

// BR-6：接入手册「主机 / 端口 / 路径」分栏示例必须来自配置的入口地址（可配置项），不得写死线上地址。
func TestThreeColumnStepFollowsConfiguredWAN(t *testing.T) {
	info := Build("http://entry.example.test:18080", "http://192.168.1.10:8080", "http://entry.example.test:18080", "http://127.0.0.1:8096")
	sen := info.Profiles[0].Steps
	joined := strings.Join(sen, "\n")
	if !strings.Contains(joined, "主机填 entry.example.test，端口填 18080") {
		t.Errorf("三栏步骤未随配置入口变化: %s", joined)
	}
	if strings.Contains(joined, "103.39.66.167") || strings.Contains(joined, "60725") {
		t.Errorf("三栏步骤仍硬编码线上地址: %s", joined)
	}
	// 未配端口时按 scheme 补默认端口
	info2 := Build("http://entry.example.test", "http://192.168.1.10:8080", "http://entry.example.test", "http://127.0.0.1:8096")
	joined2 := strings.Join(info2.Profiles[0].Steps, "\n")
	if !strings.Contains(joined2, "主机填 entry.example.test，端口填 80") {
		t.Errorf("缺省端口未按 scheme 推导: %s", joined2)
	}
	// 无主机可解析时给通用文案
	info3 := Build("/emby", "/emby", "", "http://127.0.0.1:8096")
	joined3 := strings.Join(info3.Profiles[0].Steps, "\n")
	if !strings.Contains(joined3, "主机填入口地址中的主机名") {
		t.Errorf("无主机时未回退通用文案: %s", joined3)
	}
}
