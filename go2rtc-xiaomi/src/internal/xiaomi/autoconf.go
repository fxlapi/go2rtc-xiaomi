package xiaomi

// autoconf.go — 账号自动接管的配置同步。
//
// 目标：
//  1. 登录小米账号后，自动把账号下所有摄像头写成 go2rtc 的 streams（无需手动「添加」）；
//  2. 摄像头 IP 变化后，自动更新配置文件里对应流的地址（重启后依然生效）；
//  3. 账号里新增的设备会自动补流；账号里删除的设备只会清理「自动创建」的流，
//     用户自己手工写的流不会被删除。
//
// 实现要点：
//  - 以 did（设备号）作为身份主键，IP 只是可变属性；双镜头机型（cw501d）
//    按 channel=0/1 拆成两路，其它机型一路。
//  - 同步结果写回 go2rtc.yaml（app.EditConfig 行级编辑，保留紧凑列表写法），
//    同时对运行中的 stream 调用 Patch/New/Delete，下一次重连即使用新地址。
//  - 自动创建的流名记录在 xiaomi_auto_streams，只有这些流会在设备消失时被删除。
//  - 账号区域记录在 xiaomi_region，登录时拿不到区域，默认 cn，可从已有流地址推断。

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/streams"
)

const (
	cfgKeyRegions     = "xiaomi_region"
	cfgKeyAutoStreams = "xiaomi_auto_streams"

	defaultAutoInterval = 5 * time.Minute
	minAutoInterval     = time.Minute
)

var autoCfg struct {
	enabled  bool
	interval time.Duration
}

var autoMu sync.Mutex

var autoRunning bool

// autoStreams 记录本功能自动创建的流名，用于设备从账号消失时安全清理。
var autoStreams = map[string]bool{}

// regions 记录每个账号的区域（cn/i2/us/...），访问米家云 API 需要它。
var regions = map[string]string{}

// InitAuto 读取配置并启动后台同步协程。
func InitAuto() {
	var cfg struct {
		XiaomiAuto struct {
			Enabled  *bool `yaml:"enabled"`
			Interval int   `yaml:"interval"` // 秒
		} `yaml:"xiaomi_auto"`
		Regions     map[string]string `yaml:"xiaomi_region"`
		AutoStreams []string          `yaml:"xiaomi_auto_streams"`
	}
	app.LoadConfig(&cfg)

	autoCfg.enabled = true
	if cfg.XiaomiAuto.Enabled != nil {
		autoCfg.enabled = *cfg.XiaomiAuto.Enabled
	}
	autoCfg.interval = defaultAutoInterval
	if cfg.XiaomiAuto.Interval > 0 {
		autoCfg.interval = time.Duration(cfg.XiaomiAuto.Interval) * time.Second
		if autoCfg.interval < minAutoInterval {
			autoCfg.interval = minAutoInterval
		}
	}

	autoMu.Lock()
	for user, region := range cfg.Regions {
		if region != "" {
			regions[user] = region
		}
	}
	for _, name := range cfg.AutoStreams {
		if name != "" {
			autoStreams[name] = true
		}
	}
	autoMu.Unlock()

	if !autoCfg.enabled {
		log.Info().Msg("[xiaomi] 自动同步已关闭（xiaomi_auto.enabled=false）")
		return
	}

	go autoLoop()
	log.Info().Msgf("[xiaomi] 自动同步已启用，间隔 %s", autoCfg.interval)
}

func autoLoop() {
	// 等 streams 初始化完成、账号 token 解密完成再跑首轮。
	time.Sleep(15 * time.Second)
	for {
		TriggerAutoSync("定时")
		time.Sleep(autoCfg.interval)
	}
}

// TriggerAutoSync 异步触发一轮同步，重复触发会合并。
func TriggerAutoSync(reason string) {
	if !autoCfg.enabled {
		return
	}

	autoMu.Lock()
	if autoRunning {
		autoMu.Unlock()
		return
	}
	autoRunning = true
	autoMu.Unlock()

	go func() {
		defer func() {
			autoMu.Lock()
			autoRunning = false
			autoMu.Unlock()
		}()
		syncAllAccounts(reason)
	}()
}

func snapshotTokens() map[string]string {
	cloudsMu.Lock()
	defer cloudsMu.Unlock()
	out := make(map[string]string, len(tokens))
	for user, token := range tokens {
		if token != "" {
			out[user] = token
		}
	}
	return out
}

// regionForUser 返回账号区域：优先显式配置，其次从现有流地址推断，最后 cn。
func regionForUser(user string) string {
	autoMu.Lock()
	r := regions[user]
	autoMu.Unlock()
	if r != "" {
		return r
	}

	for _, sources := range streams.GetAllSources() {
		for _, src := range sources {
			u, err := url.Parse(src)
			if err != nil || u.Scheme != "xiaomi" || u.User == nil {
				continue
			}
			if u.User.Username() != user {
				continue
			}
			if p, ok := u.User.Password(); ok && p != "" {
				setRegion(user, p)
				return p
			}
		}
	}
	setRegion(user, "cn")
	return "cn"
}

func setRegion(user, region string) {
	autoMu.Lock()
	changed := regions[user] != region
	regions[user] = region
	autoMu.Unlock()

	if changed {
		persistRegions()
	}
}

func persistRegions() {
	autoMu.Lock()
	m := make(map[string]string, len(regions))
	for k, v := range regions {
		m[k] = v
	}
	autoMu.Unlock()

	err := app.EditConfig(func(text string) (string, error) {
		return cfgSetTopLines(text, cfgKeyRegions, cfgTopMapLines(m))
	})
	if err != nil {
		log.Warn().Err(err).Msg("[xiaomi] 写入账号区域失败")
	}
}

func syncAllAccounts(reason string) {
	users := snapshotTokens()
	if len(users) == 0 {
		return
	}

	for user := range users {
		region := regionForUser(user)
		if err := syncAccount(user, region); err != nil {
			log.Warn().Err(err).Msgf("[xiaomi] 账号 %s 同步失败", user)
		}
	}
	log.Debug().Msgf("[xiaomi] 同步完成（%s）", reason)
}

// autoEntry 是一台设备期望出现在配置里的一路流。
type autoEntry struct {
	did      string
	name     string // 米家里的设备名，作为流名首选
	channel  string // 非双镜头统一为 "0"
	model    string
	ip       string
	url      string
	verified bool // IP 是否经 MAC（ARP）核实，只有核实过的才改写已有配置
}

func isDualLens(model string) bool {
	return strings.Contains(model, "cw501d")
}

func syncAccount(user, region string) error {
	res, err := cloudRequest(user, region, "/v2/home/device_list_page", "{}")
	if err != nil {
		return err
	}

	var v struct {
		List []*Device `json:"list"`
	}
	if err = json.Unmarshal(res, &v); err != nil {
		return err
	}

	devices := map[string]*Device{}
	var entries []autoEntry
	for _, d := range v.List {
		if d == nil || !d.HasCamera() {
			continue
		}
		devices[d.Did] = d
	}

	// 云端 localip 可能过期或串台，用 MAC 校正；校正不了的设备保留云端地址，
	// 但不会用来改写已有配置。
	verified := verifiedIPs(devices)

	for _, d := range devices {
		ip, ok := verified[d.Did]
		if !ok {
			ip = d.IP
		} else if d.IP != "" && d.IP != ip {
			log.Info().Msgf("[xiaomi] %s(%s) 云端 IP %s 经 MAC 校正为 %s",
				d.Name, d.Did, d.IP, ip)
		}

		channels := []string{"0"}
		if isDualLens(d.Model) {
			channels = []string{"0", "1"}
		}
		for _, ch := range channels {
			entries = append(entries, autoEntry{
				did:      d.Did,
				name:     sanitizeStreamName(d.Name),
				channel:  ch,
				model:    d.Model,
				ip:       ip,
				url:      buildCameraURLIP(user, region, d.Did, d.Model, ip, ch),
				verified: ok,
			})
		}
	}

	// 先修复历史遗留的「一个流名塞了多台设备」：这种写法只会当备用源，
	// 拆成每台设备一路，才都能单独观看。
	nameByDid := map[string]string{}
	for did, d := range devices {
		if d != nil {
			if n := sanitizeStreamName(d.Name); n != "" {
				nameByDid[did] = n
			}
		}
	}
	if err = splitMixedStreams(nameByDid); err != nil {
		log.Warn().Err(err).Msg("[xiaomi] 整理多设备流失败")
	}

	sources := streams.GetAllSources()

	updates := map[string][]string{}        // 已有流：新的来源列表
	runtimePatch := map[string]string{}     // 单来源流：运行中可热换地址
	runtimeRebuild := map[string][]string{} // 多来源流：重建 stream 对象
	newStreams := map[string]string{}       // 需要新建的自动流
	deletes := []string{}
	matched := map[string]bool{}
	needPersist := false
	renamedFrom := map[string]string{} // 旧名 -> 新名（按设备名改名）

	for _, e := range entries {
		name, index, current := findStream(sources, e.did, e.channel)
		if name != "" {
			matched[name] = true

			// 自动接入的流，名字跟米家里的设备名走；用户自己写的流不动。
			if e.name != "" {
				autoMu.Lock()
				owned := autoStreams[name]
				if !owned && name == baseStreamName(e) {
					// 名字已经是设备名：视为自动接管（重装/清空登记后也能恢复登记）
					autoStreams[name] = true
					owned = true
					needPersist = true
				}
				autoMu.Unlock()
				if owned {
					desired := uniqueStreamNameExcept(baseStreamName(e), sources, name)
					if desired != name {
						renamedFrom[name] = desired
						deletes = append(deletes, name)
						updates[desired] = sources[name]
						sources[desired] = sources[name]
						delete(sources, name)
						matched[desired] = true
						name = desired
					}
				}
			}

			if e.ip == "" || sourceHost(current) == e.ip {
				continue
			}
			if !e.verified {
				// 只有 MAC 核实过的地址才能改写已有配置，避免云端旧 IP 把能用
				// 的流改坏。
				log.Debug().Msgf("[xiaomi] %s 的云端地址 %s 未经 MAC 核实，暂不改写", name, e.ip)
				continue
			}
			// 只换 IP，保留用户设置的 subtype/audio/channel 等参数
			newURL := retargetURL(current, e.ip)
			if newURL == current {
				continue
			}
			list := sources[name]
			updated := make([]string, len(list))
			copy(updated, list)
			updated[index] = newURL
			updates[name] = updated
			if len(list) == 1 {
				runtimePatch[name] = newURL
			} else {
				runtimeRebuild[name] = updated
			}
			continue
		}

		name = uniqueStreamName(baseStreamName(e), sources)
		newStreams[name] = e.url
		sources[name] = []string{e.url} // 占位，避免后续设备重名
	}

	// 清理自动创建但账号里已不存在的设备流。
	autoMu.Lock()
	tracked := make([]string, 0, len(autoStreams))
	for name := range autoStreams {
		tracked = append(tracked, name)
	}
	autoMu.Unlock()

	for _, name := range tracked {
		if matched[name] {
			continue
		}
		srcs := streams.GetAllSources()[name]
		gone := true
		for _, src := range srcs {
			if did := sourceDid(src); did != "" && devices[did] != nil {
				gone = false
				break
			}
		}
		if !gone {
			continue
		}
		deletes = append(deletes, name)
	}

	// 一次性写配置：更新 + 新增 + 删除。
	if len(updates)+len(newStreams)+len(deletes) > 0 {
		merged := map[string][]string{}
		for name, list := range updates {
			merged[name] = list
		}
		for name, list := range runtimeRebuild {
			if _, err := streams.New(name, list...); err != nil {
				log.Warn().Err(err).Msgf("[xiaomi] 重建流 %s 失败", name)
			} else {
				log.Info().Msgf("[xiaomi] %s 已按新地址重建（%d 路来源）", name, len(list))
			}
		}
		for name, rawURL := range newStreams {
			merged[name] = []string{rawURL}
		}

		err = app.EditConfig(func(text string) (string, error) {
			return cfgSetStreams(text, merged, deletes)
		})
		if err != nil {
			return fmt.Errorf("写入 streams 配置失败: %w", err)
		}

		// 配置写成功后才动运行中的流，避免两边不一致。
		for name, rawURL := range runtimePatch {
			if _, err := streams.Patch(name, rawURL); err != nil {
				log.Warn().Err(err).Msgf("[xiaomi] 更新流 %s 地址失败", name)
			} else {
				log.Info().Msgf("[xiaomi] %s 的地址已更新为 %s", name, rawURL)
			}
		}
		for name, list := range runtimeRebuild {
			if _, err := streams.New(name, list...); err != nil {
				log.Warn().Err(err).Msgf("[xiaomi] 重建流 %s 失败", name)
			} else {
				log.Info().Msgf("[xiaomi] %s 已按新地址重建（%d 路来源）", name, len(list))
			}
		}
		for name, rawURL := range newStreams {
			if _, err := streams.New(name, rawURL); err != nil {
				log.Warn().Err(err).Msgf("[xiaomi] 创建流 %s 失败", name)
				continue
			}
			autoMu.Lock()
			autoStreams[name] = true
			autoMu.Unlock()
			log.Info().Msgf("[xiaomi] 自动接入 %s（%s）", name, rawURL)
		}
		for old, nn := range renamedFrom {
			if _, err := streams.New(nn, updates[nn]...); err != nil {
				log.Warn().Err(err).Msgf("[xiaomi] 按设备名改名失败 %s -> %s", old, nn)
				continue
			}
			streams.Delete(old)
			autoMu.Lock()
			delete(autoStreams, old)
			autoStreams[nn] = true
			autoMu.Unlock()
			log.Info().Msgf("[xiaomi] 流名已按设备名改为 %s（原 %s）", nn, old)
		}

		for _, name := range deletes {
			if _, ok := renamedFrom[name]; ok {
				continue
			}
			streams.Delete(name)
			autoMu.Lock()
			delete(autoStreams, name)
			autoMu.Unlock()
			log.Info().Msgf("[xiaomi] 设备已不在账号中，移除自动流 %s", name)
		}

		if len(newStreams) > 0 || len(deletes) > 0 || len(renamedFrom) > 0 || needPersist {
			persistAutoStreams()
		}
		log.Info().Msgf("[xiaomi] 同步完成：新增 %d 路，更新 IP %d 路，移除 %d 路",
			len(newStreams), len(updates), len(deletes))
	}

	// 登记表有变化但没有其它改动时也要落盘（否则重启后登记表又是空的）。
	if needPersist {
		persistAutoStreams()
	}

	return nil
}

func persistAutoStreams() {
	autoMu.Lock()
	list := make([]string, 0, len(autoStreams))
	for name := range autoStreams {
		list = append(list, name)
	}
	autoMu.Unlock()
	sort.Strings(list)

	lines := make([]string, 0, len(list))
	for _, name := range list {
		lines = append(lines, "  - "+name)
	}

	err := app.EditConfig(func(text string) (string, error) {
		return cfgSetTopLines(text, cfgKeyAutoStreams, lines)
	})
	if err != nil {
		log.Warn().Err(err).Msg("[xiaomi] 写入自动流清单失败")
	}
}

func buildCameraURLIP(user, region, did, model, ip, channel string) string {
	raw := fmt.Sprintf("xiaomi://%s:%s@%s?did=%s&model=%s", user, region, ip, did, model)
	if isDualLens(model) {
		raw += "&channel=" + channel
	}
	return raw
}

func baseStreamName(e autoEntry) string {
	if e.name != "" {
		if e.channel == "1" {
			return e.name + "2"
		}
		if isDualLens(e.model) {
			return e.name + "1"
		}
		return e.name
	}

	base := "mi"
	if len(e.did) >= 4 {
		base += e.did[len(e.did)-4:]
	} else {
		base += e.did
	}
	if e.channel == "1" {
		base += "2"
	}
	return base
}

func uniqueStreamName(base string, existing map[string][]string) string {
	return uniqueStreamNameExcept(base, existing, "")
}

// uniqueStreamNameExcept 生成唯一流名时忽略 except（通常是被改名的老名字，
// 它即将被删除，不能算占用）。
func uniqueStreamNameExcept(base string, existing map[string][]string, except string) string {
	if _, ok := existing[base]; !ok || base == except {
		return base
	}
	for i := 2; ; i++ {
		name := fmt.Sprintf("%s-%d", base, i)
		if _, ok := existing[name]; !ok || name == except {
			return name
		}
	}
}

// findStream 在所有流里找 did（及通道）匹配的那一路。
// channel 对单镜头机型按 "0" 归一：没有 channel 参数也视为镜头 1。
func findStream(sources map[string][]string, did, channel string) (name string, index int, src string) {
	for n, list := range sources {
		for i, s := range list {
			if sourceDid(s) != did {
				continue
			}
			if sourceChannel(s) != channel {
				continue
			}
			return n, i, s
		}
	}
	return "", 0, ""
}

func sourceDid(src string) string {
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "xiaomi" {
		return ""
	}
	return u.Query().Get("did")
}

func sourceHost(src string) string {
	u, err := url.Parse(src)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// retargetURL 只替换流地址里的摄像头 IP，其余参数（subtype/audio/channel/
// did/model 及 userinfo）原样保留。
func retargetURL(src, ip string) string {
	u, err := url.Parse(src)
	if err != nil || ip == "" {
		return src
	}
	u.Host = ip
	return u.String()
}

func sourceChannel(src string) string {
	u, err := url.Parse(src)
	if err != nil {
		return ""
	}
	if ch := u.Query().Get("channel"); ch != "" {
		return ch
	}
	return "0"
}

// splitMixedStreams 把「一个流名包含多台不同 did」的条目拆开：
// 第一台设备沿用原名，其余设备各建一路 miXXXX。双摄的两个 channel 属于
// 同一台设备，不会被拆散。
func splitMixedStreams(nameByDid map[string]string) error {
	sources := streams.GetAllSources()

	autoMu.Lock()
	isAuto := map[string]bool{}
	for name := range autoStreams {
		isAuto[name] = true
	}
	autoMu.Unlock()

	updates, created := planMixedSplit(sources, nameByDid)

	view := map[string][]string{}
	for name, list := range sources {
		view[name] = list
	}
	for name, list := range updates {
		view[name] = list
	}
	for name, list := range created {
		view[name] = list
	}

	dupes := planDedupe(view, isAuto)
	for name, list := range dupes.updates {
		if _, ok := created[name]; ok {
			created[name] = list
		} else {
			updates[name] = list
		}
	}
	for _, name := range dupes.deletes {
		delete(created, name)
	}

	if len(created) == 0 && len(updates) == 0 && len(dupes.deletes) == 0 {
		return nil
	}

	merged := map[string][]string{}
	for name, list := range updates {
		merged[name] = list
	}
	for name, list := range created {
		merged[name] = list
	}

	err := app.EditConfig(func(text string) (string, error) {
		return cfgSetStreams(text, merged, dupes.deletes)
	})
	if err != nil {
		return err
	}

	for _, name := range dupes.deletes {
		streams.Delete(name)
		log.Info().Msgf("[xiaomi] 同一设备重复出现在多个流，已移除多余的 %s", name)
	}

	for name, list := range updates {
		if len(list) == 0 {
			streams.Delete(name)
			continue
		}
		if _, err := streams.New(name, list...); err != nil {
			log.Warn().Err(err).Msgf("[xiaomi] 重建流 %s 失败", name)
		}
	}
	for name, list := range created {
		if _, err := streams.New(name, list...); err != nil {
			log.Warn().Err(err).Msgf("[xiaomi] 拆分流 %s 失败", name)
			continue
		}
		autoMu.Lock()
		autoStreams[name] = true
		autoMu.Unlock()
		log.Info().Msgf("[xiaomi] 一个流名混有多台设备，已拆出 %s", name)
	}
	if len(created) > 0 {
		persistAutoStreams()
	}
	return nil
}

// planMixedSplit 是拆分的纯逻辑部分：返回需要改写的流和需要新建的流。
func planMixedSplit(sources map[string][]string, nameByDid map[string]string) (updates, created map[string][]string) {
	updates = map[string][]string{}
	created = map[string][]string{}

	used := map[string]bool{}
	for name := range sources {
		used[name] = true
	}

	for name, list := range sources {
		dids := map[string]bool{}
		for _, src := range list {
			if did := sourceDid(src); did != "" {
				dids[did] = true
			}
		}
		if len(dids) <= 1 {
			continue
		}

		keepDid := sourceDid(list[0])
		keep := []string{}
		others := map[string][]string{}

		for _, src := range list {
			did := sourceDid(src)
			switch {
			case did == "" || did == keepDid:
				keep = append(keep, src)
			default:
				others[did] = append(others[did], src)
			}
		}
		if len(others) == 0 {
			continue
		}
		updates[name] = keep

		for did, urls := range others {
			base := ""
			if nameByDid != nil {
				base = nameByDid[did]
			}
			if base == "" {
				base = "mi" + didTail(did)
			} else if !isDualLens(sourceModel(urls[0])) || sourceChannel(urls[0]) == "0" {
				// 单镜头或双摄镜头1：直接用设备名；双摄镜头2 追加 2
			}
			if base != "" && isDualLens(sourceModel(urls[0])) && sourceChannel(urls[0]) == "1" {
				base += "2"
			}
			nn := uniqueNameInSet(base, used)
			used[nn] = true
			created[nn] = urls
		}
	}
	return updates, created
}

func uniqueNameInSet(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for i := 2; ; i++ {
		name := fmt.Sprintf("%s-%d", base, i)
		if !used[name] {
			return name
		}
	}
}

func didTail(did string) string {
	if len(did) >= 4 {
		return did[len(did)-4:]
	}
	return did
}

type dedupePlan struct {
	updates map[string][]string
	deletes []string
}

// planDedupe 去掉同一台设备被配置到多个流名下的重复（只删自动创建的流，
// 用户手写的一律保留并优先作为保留方）。
func planDedupe(view map[string][]string, isAuto map[string]bool) dedupePlan {
	owner := map[string]string{}

	names := make([]string, 0, len(view))
	for name := range view {
		names = append(names, name)
	}
	sort.Strings(names)

	// 「正确名字-数字」形态的条目一律当作副本来让位，哪怕它没在自动流
	// 登记里（早前改名 bug 会留下这种孤儿条目）。
	suffix := map[string]bool{}
	for _, name := range names {
		for _, src := range view[name] {
			did := sourceKey(src)
			if did == "" {
				continue
			}
			for _, other := range names {
				if other == name || !isAutoSuffixOf(name, other) {
					continue
				}
				for _, s2 := range view[other] {
					if sourceKey(s2) == did {
						suffix[name] = true
					}
				}
			}
		}
	}

	rank := func(name string) int {
		if suffix[name] || isAuto[name] {
			return 1
		}
		return 0
	}

	for _, name := range names {
		for _, src := range view[name] {
			did := sourceKey(src)
			if did == "" {
				continue
			}
			if cur, ok := owner[did]; ok {
				if rank(name) < rank(cur) {
					owner[did] = name
				}
				continue
			}
			owner[did] = name
		}
	}

	plan := dedupePlan{updates: map[string][]string{}}
	for _, name := range names {
		var keep []string
		changed := false
		for _, src := range view[name] {
			did := sourceKey(src)
			if did != "" && owner[did] != name {
				changed = true
				continue
			}
			keep = append(keep, src)
		}
		if !changed {
			continue
		}
		if len(keep) == 0 && isAuto[name] {
			plan.deletes = append(plan.deletes, name)
			continue
		}
		// 早期改名 bug 留下的「原名字-2」条目可能已经不在自动流登记里，
		// 但只要是「正确名字 + -数字」的形态，也一并清掉。
		if len(keep) == 0 && isAutoSuffixOf(name, ownerOfName(view, name)) {
			plan.deletes = append(plan.deletes, name)
			continue
		}
		if len(keep) > 0 {
			plan.updates[name] = keep
		}
	}
	return plan
}

// sanitizeStreamName 去掉会破坏 URL/yaml 的字符，保留中文等正常名字。
func sanitizeStreamName(name string) string {
	name = strings.TrimSpace(name)
	replacer := strings.NewReplacer("/", " ", "\\", " ", "?", " ", "#", " ", "&", " ", ":", " ")
	name = replacer.Replace(name)
	name = strings.Join(strings.Fields(name), " ")
	// 「后院 双摄版」这种尾巴在双镜头上会变成「后院 双摄版1」，去掉更干净
	for _, suffix := range []string{"双摄版", "双摄"} {
		name = strings.TrimSpace(strings.TrimSuffix(name, suffix))
	}
	if len([]rune(name)) > 30 {
		name = string([]rune(name)[:30])
	}
	return name
}

// isAutoSuffixOf 判断 name 是否是 base 加「-数字」的自动改名式后缀。
func isAutoSuffixOf(name, base string) bool {
	if base == "" || name == base {
		return false
	}
	if !strings.HasPrefix(name, base+"-") {
		return false
	}
	tail := name[len(base)+1:]
	if tail == "" {
		return false
	}
	for _, r := range tail {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ownerOfName 找出 view 里与 name 同设备、且名字更短的那个流（通常是正名）。
func ownerOfName(view map[string][]string, name string) string {
	var best string
	for _, src := range view[name] {
		did := sourceKey(src)
		if did == "" {
			continue
		}
		for other, list := range view {
			if other == name || len(other) >= len(name) {
				continue
			}
			for _, s2 := range list {
				if sourceKey(s2) == did {
					if best == "" || len(other) < len(best) {
						best = other
					}
				}
			}
		}
	}
	return best
}

// sourceKey 用「设备号+镜头通道」做去重键：双摄的两个镜头是同一台设备，
// 但仍是两路独立的流，不能互相判重。
func sourceKey(src string) string {
	did := sourceDid(src)
	if did == "" {
		return ""
	}
	return did + ":" + sourceChannel(src)
}

func sourceModel(src string) string {
	u, err := url.Parse(src)
	if err != nil {
		return ""
	}
	return u.Query().Get("model")
}
