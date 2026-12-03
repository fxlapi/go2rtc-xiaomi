package xiaomi

// editconfig.go — 直接在 go2rtc 配置文本里编辑 streams / 顶层键。
//
// 为什么不用 app.PatchConfig：go2rtc 的 streams 段用的是紧凑写法
// （"- url" 和流名同缩进），pkg/yaml.Patch 插入列表时会多缩进两格，
// 把紧随其后的条目挤坏，生成非法 YAML。这里按行编辑，只动目标条目，
// 其余格式、注释、顺序原样保留。

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/AlexxIT/go2rtc/pkg/yaml"
)

var (
	reTopKey    = regexp.MustCompile(`^([A-Za-z_][\w.-]*):`)
	reStreamKey = regexp.MustCompile(`^  ([^ \t:#][^:\n]*?):(?:[ \t]*#.*)?$`)
)

// cfgSetStreams 更新/新增/删除 streams 段条目。
// updates 的值是完整的来源列表（1 个 URL 写成单个值，多个写成列表）。
func cfgSetStreams(text string, updates map[string][]string, deletes []string) (string, error) {
	lines := splitLines(text)

	start, end, ok := findTopBlock(lines, "streams")
	if !ok {
		// 没有 streams 段就在末尾新建
		var b strings.Builder
		b.WriteString(strings.TrimRight(text, "\n"))
		b.WriteString("\nstreams:\n")
		for name, urls := range updates {
			b.WriteString("  " + name + ":\n")
			for _, u := range urls {
				b.WriteString("  - " + u + "\n")
			}
		}
		return validateYAML(b.String())
	}

	del := map[string]bool{}
	for _, n := range deletes {
		del[n] = true
	}

	var out []string
	out = append(out, lines[:start]...)

	seen := map[string]bool{}
	i := start
	for i < end {
		name, isKey := streamKey(lines[i])
		if !isKey {
			out = append(out, lines[i])
			i++
			continue
		}

		j := i + 1
		for j < end {
			if _, ok := streamKey(lines[j]); ok {
				break
			}
			j++
		}

		switch {
		case del[name]:
			// 删除：整条跳过
		case updates[name] != nil:
			out = append(out, "  "+name+":")
			out = appendURLs(out, updates[name])
			seen[name] = true
		default:
			out = append(out, lines[i:j]...)
		}
		i = j
	}

	// 追加全新条目
	for name, urls := range updates {
		if seen[name] || del[name] {
			continue
		}
		out = append(out, "  "+name+":")
		out = appendURLs(out, urls)
	}

	out = append(out, lines[end:]...)
	return validateYAML(strings.Join(out, "\n"))
}

// cfgSetTopLines 用给定行替换某个顶层键的内容；value 为 nil 表示删除该键。
func cfgSetTopLines(text, key string, value []string) (string, error) {
	lines := splitLines(text)

	if start, end, ok := findTopBlock(lines, key); ok {
		var out []string
		out = append(out, lines[:start-1]...)
		if value != nil {
			out = append(out, key+":")
			out = append(out, value...)
		}
		out = append(out, lines[end:]...)
		return validateYAML(strings.Join(out, "\n"))
	}

	if value == nil {
		return text, nil
	}

	var b strings.Builder
	b.WriteString(strings.TrimRight(text, "\n"))
	b.WriteString("\n" + key + ":\n")
	for _, line := range value {
		b.WriteString(line + "\n")
	}
	return validateYAML(b.String())
}

func cfgTopMapLines(entries map[string]string) []string {
	lines := make([]string, 0, len(entries))
	for k, v := range entries {
		lines = append(lines, fmt.Sprintf("  %q: %s", k, v))
	}
	return lines
}

func appendURLs(out []string, urls []string) []string {
	for _, u := range urls {
		out = append(out, "  - "+u)
	}
	return out
}

// findTopBlock 返回顶层键 key 的内容区间 [start, end)：start 是键所在行的下一行，
// end 是下一个顶层键的行号（或 EOF）。
func findTopBlock(lines []string, key string) (start, end int, ok bool) {
	for i, line := range lines {
		if strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		m := reTopKey.FindStringSubmatch(line)
		if m == nil || m[1] != key {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			l := lines[j]
			if l == "" || strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t") ||
				strings.HasPrefix(l, "#") || strings.HasPrefix(l, "-") {
				continue
			}
			return i + 1, j, true
		}
		return i + 1, len(lines), true
	}
	return 0, 0, false
}

func streamKey(line string) (string, bool) {
	m := reStreamKey.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return m[1], true
}

func splitLines(text string) []string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func validateYAML(text string) (string, error) {
	var probe map[string]any
	if err := yaml.Unmarshal([]byte(text), &probe); err != nil {
		return "", fmt.Errorf("编辑配置后不是合法 YAML：%w", err)
	}
	return text, nil
}
