package xiaomi

// arpresolve.go — 用 ARP/MAC 校正米家云端返回的 localip。
//
// 米家云端的 localip 并不可靠：设备换过 IP、掉线过、或者同型号设备
// 上下线时，云端可能给出一段时间内的旧地址（实测出现过两台设备拿到
// 同一个 IP）。摄像头执行 DHCP 后真正可信的是 MAC，所以这里：
//   1. 读 /proc/net/arp 建立 mac -> ip 映射；
//   2. 云端 IP 没命中时，向该 IP 和本机各 /24 网段发一个 UDP 包触发 ARP；
//   3. 再读一次 ARP，按 MAC 确认 IP。
// 只有 MAC 对上的地址才会用来改写已有配置，避免把能用的流改坏。

import (
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

var arpFile = "/proc/net/arp"

func normalizeMAC(mac string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(mac), "-", ":"))
}

// readARP 返回 mac -> ip（只取完整条目 Flags=0x2）。
func readARP() map[string]string {
	out := map[string]string{}

	data, err := os.ReadFile(arpFile)
	if err != nil {
		return out
	}

	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[0] == "IP" {
			continue
		}
		if fields[2] != "0x2" {
			continue
		}
		mac := normalizeMAC(fields[3])
		if mac == "" || mac == "00:00:00:00:00:00" {
			continue
		}
		out[mac] = fields[0]
	}
	return out
}

// triggerARP 向候选地址发一个 UDP 包，目的只是让内核发出 ARP 请求。
func triggerARP(ips []string) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 64)

	for _, ip := range ips {
		wg.Add(1)
		sem <- struct{}{}
		go func(ip string) {
			defer wg.Done()
			defer func() { <-sem }()
			conn, err := net.DialTimeout("udp", net.JoinHostPort(ip, "9"), 300*time.Millisecond)
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte{0})
			_ = conn.Close()
		}(ip)
	}
	wg.Wait()
}

// localSubnetIPs 枚举本机各 IPv4 网段的地址（每个网段最多一个 /24）。
func localSubnetIPs() []string {
	var out []string
	seen := map[string]bool{}

	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok || ipnet.IP.To4() == nil {
				continue
			}
			ip := ipnet.IP.To4()
			prefix := net.IPv4(ip[0], ip[1], ip[2], 0).String()
			if seen[prefix] {
				continue
			}
			seen[prefix] = true
			for i := 1; i < 255; i++ {
				out = append(out, net.IPv4(ip[0], ip[1], ip[2], byte(i)).String())
			}
		}
	}
	return out
}

// verifiedIPs 返回 did -> 经 MAC 校验过的 IP。无法确认的设备不出现在结果里。
func verifiedIPs(devices map[string]*Device) map[string]string {
	verified := map[string]string{}
	if _, err := os.Stat(arpFile); err != nil {
		return verified
	}

	arp := readARP()

	type pending struct {
		did string
		mac string
	}
	var unresolved []pending
	var candidates []string

	for _, d := range devices {
		mac := normalizeMAC(d.MAC)
		if mac == "" {
			continue
		}
		if ip, ok := arp[mac]; ok {
			verified[d.Did] = ip
			continue
		}
		unresolved = append(unresolved, pending{did: d.Did, mac: mac})
		if d.IP != "" {
			candidates = append(candidates, d.IP)
		}
	}

	if len(unresolved) == 0 {
		return verified
	}

	// 云端地址先探一次；仍解析不出来再扫本机网段。
	triggerARP(candidates)
	time.Sleep(400 * time.Millisecond)

	arp = readARP()
	for _, p := range unresolved {
		if ip, ok := arp[p.mac]; ok {
			verified[p.did] = ip
		}
	}

	missing := 0
	for _, p := range unresolved {
		if _, done := verified[p.did]; !done {
			missing++
		}
	}

	if missing > 0 {
		scan := localSubnetIPs()
		if len(scan) > 0 {
			triggerARP(scan)
			time.Sleep(600 * time.Millisecond)
			arp = readARP()
			for _, p := range unresolved {
				if _, done := verified[p.did]; done {
					continue
				}
				if ip, ok := arp[p.mac]; ok {
					verified[p.did] = ip
				}
			}
		}
	}

	return verified
}
