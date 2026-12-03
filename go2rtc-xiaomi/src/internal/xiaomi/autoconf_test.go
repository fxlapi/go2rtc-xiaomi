package xiaomi

import (
	"strings"
	"testing"
)

func TestSourceChannelDefault(t *testing.T) {
	if got := sourceChannel("xiaomi://u:cn@1.2.3.4?did=1&model=x"); got != "0" {
		t.Fatalf("channel default = %q", got)
	}
	if got := sourceChannel("xiaomi://u:cn@1.2.3.4?did=1&model=x&channel=1"); got != "1" {
		t.Fatalf("channel = %q", got)
	}
}

func TestFindStreamByDidAndChannel(t *testing.T) {
	sources := map[string][]string{
		"a": {"xiaomi://u:cn@1.1.1.1?did=111&model=m"},
		"b": {"xiaomi://u:cn@1.1.1.2?did=222&model=isa.camera.cw501d&channel=0",
			"xiaomi://u:cn@1.1.1.2?did=222&model=isa.camera.cw501d&channel=1"},
	}

	name, idx, src := findStream(sources, "111", "0")
	if name != "a" || idx != 0 {
		t.Fatalf("single: %q %d %q", name, idx, src)
	}

	name, idx, _ = findStream(sources, "222", "1")
	if name != "b" || idx != 1 {
		t.Fatalf("dual channel1: %q %d", name, idx)
	}

	if name, _, _ := findStream(sources, "333", "0"); name != "" {
		t.Fatalf("unknown did matched %q", name)
	}
}

func TestBuildCameraURL(t *testing.T) {
	got := buildCameraURLIP("u", "cn", "1144527959", "isa.camera.cw501d", "10.0.0.9", "1")
	want := "xiaomi://u:cn@10.0.0.9?did=1144527959&model=isa.camera.cw501d&channel=1"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	if got := buildCameraURLIP("u", "cn", "79932011", "chuangmi.camera.ipc009", "10.0.0.8", "0"); got !=
		"xiaomi://u:cn@10.0.0.8?did=79932011&model=chuangmi.camera.ipc009" {
		t.Fatalf("single got %q", got)
	}
}

func TestUniqueStreamName(t *testing.T) {
	existing := map[string][]string{"mi7959": {"x"}, "mi7959-2": {"y"}}
	if got := uniqueStreamName("mi7959", existing); got != "mi7959-3" {
		t.Fatalf("got %q", got)
	}
	if got := uniqueStreamName("mi8888", existing); got != "mi8888" {
		t.Fatalf("got %q", got)
	}
}

func TestRetargetURLKeepsParams(t *testing.T) {
	in := "xiaomi://4589157:cn@192.168.168.104?did=76403852&model=chuangmi.camera.ipc013&subtype=3"
	out := retargetURL(in, "192.168.168.200")
	want := "xiaomi://4589157:cn@192.168.168.200?did=76403852&model=chuangmi.camera.ipc013&subtype=3"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
	if sourceHost(out) != "192.168.168.200" {
		t.Fatalf("host = %q", sourceHost(out))
	}
}

func TestPlanMixedSplit(t *testing.T) {
	sources := map[string][]string{
		"zhuwo": {"xiaomi://u:cn@1.1.1.1?did=79932011&model=f",
			"xiaomi://u:cn@1.1.1.2?did=1146882505&model=d"},
		"houyuan2": {
			"xiaomi://u:cn@1.1.1.3?did=1170944432&model=c&channel=1",
			"xiaomi://u:cn@1.1.1.4?did=1109995048&model=d",
			"xiaomi://u:cn@1.1.1.5?did=1145039298&model=d",
		},
		"houyuan1": {"xiaomi://u:cn@1.1.1.3?did=1170944432&model=c&channel=0"},
	}

	updates, created := planMixedSplit(sources, nil)

	if len(updates["zhuwo"]) != 1 {
		t.Fatalf("zhuwo keep = %v", updates["zhuwo"])
	}
	if len(updates["houyuan2"]) != 1 {
		t.Fatalf("houyuan2 keep = %v", updates["houyuan2"])
	}
	if _, ok := updates["houyuan1"]; ok {
		t.Fatalf("双摄同 did 被误拆: %v", updates)
	}
	if len(created) != 3 {
		t.Fatalf("created = %v", created)
	}
	if _, ok := created["mi2505"]; !ok {
		t.Fatalf("missing mi2505: %v", created)
	}

	// 有设备名时优先用设备名，而不是 miXXXX
	_, created2 := planMixedSplit(sources, map[string]string{"1146882505": "云台版浙江"})
	if _, ok := created2["云台版浙江"]; !ok {
		t.Fatalf("设备名没用上: %v", created2)
	}
}

func TestPlanDedupe(t *testing.T) {
	view := map[string][]string{
		"mi2505":   {"xiaomi://u:cn@1.1.1.1?did=1146882505&model=d"},
		"mi2505-2": {"xiaomi://u:cn@1.1.1.1?did=1146882505&model=d"},
		"zhuwo":    {"xiaomi://u:cn@1.1.1.2?did=79932011&model=f"},
	}
	auto := map[string]bool{"mi2505": true, "mi2505-2": true}

	plan := planDedupe(view, auto)
	if len(plan.deletes) != 1 || plan.deletes[0] != "mi2505-2" {
		t.Fatalf("deletes = %v", plan.deletes)
	}
	if _, ok := plan.updates["zhuwo"]; ok {
		t.Fatalf("用户流被误删: %v", plan.updates)
	}
}

func TestBaseStreamNameByDeviceName(t *testing.T) {
	if got := baseStreamName(autoEntry{name: "电脑房间", did: "1144658198"}); got != "电脑房间" {
		t.Fatalf("got %q", got)
	}
	dual := autoEntry{name: "后院", model: "isa.camera.cw501d", channel: "1"}
	if got := baseStreamName(dual); got != "后院2" {
		t.Fatalf("got %q", got)
	}
	if got := sanitizeStreamName("后院 双摄版"); got != "后院" {
		t.Fatalf("got %q", got)
	}
	if got := sanitizeStreamName("a/b?c"); got != "a b c" {
		t.Fatalf("got %q", got)
	}
}

func TestCfgSetChineseWithSpace(t *testing.T) {
	in := "streams:\n  old:\n  - xiaomi://u:cn@1.1.1.1?did=1\n"
	out, err := cfgSetStreams(in, map[string][]string{
		"电脑房间":    {"xiaomi://u:cn@1.1.1.1?did=1"},
		"后院 双摄版1": {"xiaomi://u:cn@1.1.1.2?did=2"},
	}, []string{"old"})
	if err != nil {
		t.Fatalf("err %v", err)
	}
	for _, want := range []string{"电脑房间:", "- xiaomi://u:cn@1.1.1.1?did=1", "后院 双摄版1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "  old:") {
		t.Fatalf("old 未删除:\n%s", out)
	}
}

func TestRenameIgnoresSelf(t *testing.T) {
	sources := map[string][]string{
		"云台版浙江": {"xiaomi://u:cn@1.1.1.1?did=1"},
	}
	if got := uniqueStreamNameExcept("云台版浙江", sources, "云台版浙江"); got != "云台版浙江" {
		t.Fatalf("改名时自己的名字被当成占用: %q", got)
	}
}

func TestCfgSetChineseKeyUpdateDelete(t *testing.T) {
	in := "streams:\n  电脑房间:\n  - xiaomi://u:cn@1.1.1.1?did=1\n  厨房-2:\n  - xiaomi://u:cn@1.1.1.2?did=2\n  主卧:\n  - xiaomi://u:cn@1.1.1.3?did=3\nwebrtc:\n  ice_lite: true\n"
	out, err := cfgSetStreams(in, map[string][]string{"电脑房间": {"xiaomi://u:cn@9.9.9.9?did=1"}}, []string{"厨房-2"})
	if err != nil {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(out, "厨房-2") {
		t.Fatalf("中文键没删掉:\n%s", out)
	}
	if !strings.Contains(out, "9.9.9.9") {
		t.Fatalf("中文键没更新:\n%s", out)
	}
	if !strings.Contains(out, "  主卧:") {
		t.Fatalf("无关中文键被破坏:\n%s", out)
	}
}

func TestDedupeRemovesUnregisteredSuffix(t *testing.T) {
	view := map[string][]string{
		"厨房":   {"xiaomi://u:cn@1.1.1.1?did=76403852&model=x"},
		"厨房-2": {"xiaomi://u:cn@1.1.1.1?did=76403852&model=x"},
	}
	plan := planDedupe(view, map[string]bool{"厨房": true})
	if len(plan.deletes) != 1 || plan.deletes[0] != "厨房-2" {
		t.Fatalf("没有清掉未登记的 -2 条目: %v", plan.deletes)
	}
}

func TestDedupeKeepsDualLensChannels(t *testing.T) {
	view := map[string][]string{
		"后院1": {"xiaomi://u:cn@1.1.1.1?did=1170944432&model=isa.camera.cw501d&channel=0"},
		"后院2": {"xiaomi://u:cn@1.1.1.1?did=1170944432&model=isa.camera.cw501d&channel=1"},
	}
	plan := planDedupe(view, map[string]bool{"后院1": true, "后院2": true})
	if len(plan.deletes) != 0 || len(plan.updates) != 0 {
		t.Fatalf("双摄两路被误判重复: deletes=%v updates=%v", plan.deletes, plan.updates)
	}
}
