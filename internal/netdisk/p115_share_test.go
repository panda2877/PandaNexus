package netdisk

import "testing"

func TestParseP115Share(t *testing.T) {
	cases := []struct {
		in        string
		code, pwd string
		wantErr   bool
	}{
		{"https://115.com/s/sw3abc123?password=abcd", "sw3abc123", "abcd", false},
		{"https://115cdn.com/s/sw3abc123", "sw3abc123", "", false},
		{"https://115.com/s/sw3abc123#", "sw3abc123", "", false},
		{"https://www.115.com/s/sw3abc123/?pwd=9z8y", "sw3abc123", "9z8y", false},
		{"看看这个 https://115.com/s/sw3abc123 提取码: q1w2", "sw3abc123", "q1w2", false},
		{"https://pan.quark.cn/s/abc", "", "", true},
		{"https://115.com/", "", "", true},
		{"", "", "", true},
	}
	for _, tc := range cases {
		got, err := ParseP115Share(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("%q: 期望报错，得到 %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: 不应报错: %v", tc.in, err)
		}
		if got.ShareCode != tc.code || got.ReceiveCode != tc.pwd {
			t.Fatalf("%q: got code=%q pwd=%q want code=%q pwd=%q", tc.in, got.ShareCode, got.ReceiveCode, tc.code, tc.pwd)
		}
	}
}
