package server

import (
	"reflect"
	"testing"
)

func TestSupportedChannelsPanHubSources(t *testing.T) {
	wantAll := []string{"115", "夸克", "百度", "其他网盘"}
	for _, kind := range []string{"panhub", "melost", "quark4k", "dyyjv", "pansearch", "ouge", "wanou"} {
		if got := supportedChannels(kind, ""); !reflect.DeepEqual(got, wantAll) {
			t.Errorf("supportedChannels(%q, \"\") = %v, want %v", kind, got, wantAll)
		}
		// 显式 tags 优先于 kind 推导。
		if got := supportedChannels(kind, "quark"); !reflect.DeepEqual(got, []string{"夸克"}) {
			t.Errorf("supportedChannels(%q, quark) = %v, want [夸克]", kind, got)
		}
	}
}
