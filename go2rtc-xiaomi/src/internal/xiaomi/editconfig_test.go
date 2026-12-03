package xiaomi

import (
	"strings"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/yaml"
)

const testConfig = `log:
  level: info
api:
  listen: 0.0.0.0:1984
streams:
  dianshi:
  - xiaomi://u:cn@192.168.1.184?did=1144527959&model=m
  n2:
  - xiaomi://u:cn@192.168.1.178?did=267768886&model=m
  houyuan2:
  - xiaomi://u:cn@192.168.1.130?did=1170944432&model=isa.camera.cw501d&channel=1
  - xiaomi://u:cn@192.168.1.180?did=1109995048&model=m
webrtc:
  ice_lite: true
xiaomi:
  "1": ENC:xx
`

func TestCfgSetStreamsUpdateAddDelete(t *testing.T) {
	out, err := cfgSetStreams(testConfig,
		map[string][]string{
			"dianshi": {"xiaomi://u:cn@10.0.0.9?did=1144527959&model=m"},
			"mi7959":  {"xiaomi://u:cn@10.0.0.9?did=1144527959&model=m"},
		},
		[]string{"n2"},
	)
	if err != nil {
		t.Fatalf("patch failed: %v", err)
	}

	var cfg struct {
		Streams map[string]any `yaml:"streams"`
	}
	if err := yaml.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatalf("invalid yaml: %v", err)
	}

	if _, ok := cfg.Streams["n2"]; ok {
		t.Fatalf("n2 not deleted:\n%s", out)
	}
	if _, ok := cfg.Streams["mi7959"]; !ok {
		t.Fatalf("mi7959 not added:\n%s", out)
	}
	if !strings.Contains(out, "10.0.0.9?did=1144527959") {
		t.Fatalf("dianshi not updated:\n%s", out)
	}
	// 未触碰的多来源条目必须保留两路
	if !strings.Contains(out, "did=1109995048") || !strings.Contains(out, "channel=1") {
		t.Fatalf("houyuan2 damaged:\n%s", out)
	}
	// 其它顶层段不受影响
	if !strings.Contains(out, "ice_lite: true") || !strings.Contains(out, `"1": ENC:xx`) {
		t.Fatalf("other sections damaged:\n%s", out)
	}
}

func TestCfgSetStreamsMultiSource(t *testing.T) {
	out, err := cfgSetStreams(testConfig, map[string][]string{
		"houyuan2": {
			"xiaomi://u:cn@10.0.0.1?did=1170944432&model=isa.camera.cw501d&channel=1",
			"xiaomi://u:cn@10.0.0.2?did=1109995048&model=m",
		},
	}, nil)
	if err != nil {
		t.Fatalf("patch failed: %v", err)
	}
	if !strings.Contains(out, "10.0.0.1?did=1170944432") || !strings.Contains(out, "10.0.0.2?did=1109995048") {
		t.Fatalf("multi-source not replaced:\n%s", out)
	}
	if strings.Contains(out, "192.168.1.180") {
		t.Fatalf("old source left behind:\n%s", out)
	}
}

func TestCfgSetTopLines(t *testing.T) {
	out, err := cfgSetTopLines(testConfig, cfgKeyAutoStreams, []string{"  - mi7959", "  - mi8888"})
	if err != nil {
		t.Fatalf("top add failed: %v", err)
	}

	var cfg struct {
		Auto []string `yaml:"xiaomi_auto_streams"`
	}
	if err := yaml.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatalf("invalid yaml: %v", err)
	}
	if len(cfg.Auto) != 2 {
		t.Fatalf("auto list = %v", cfg.Auto)
	}

	// 再次替换不能重复插入
	out2, err := cfgSetTopLines(out, cfgKeyAutoStreams, []string{"  - mi7959"})
	if err != nil {
		t.Fatalf("top replace failed: %v", err)
	}
	if strings.Count(out2, cfgKeyAutoStreams+":") != 1 {
		t.Fatalf("duplicated key:\n%s", out2)
	}
}
