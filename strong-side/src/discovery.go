package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"time"
)

// Beacon is the UDP payload broadcast every few seconds so the dsh plugin can
// discover this machine without any manual IP configuration.
type Beacon struct {
	App        string `json:"app"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Version    string `json:"version"`
	Permission string `json:"permission"`
	Busy       bool   `json:"busy"`
	TS         int64  `json:"ts"`
	// Sig 是用配对令牌算出来的 HMAC，覆盖 Host/Port/TS。
	//
	// 广播本身是明文 UDP，同网段任何人都能伪造一条 "我是 <你的强机名>，地址
	// 是我"。弱机如果照单全收，就会把 Bearer 令牌发到伪造者那里。
	// 有了签名，已经配对的弱机能立刻识别出"这条广播不是那台机器发的"。
	Sig string `json:"sig,omitempty"`
}

// HMAC 域分隔。广播签名和挑战应答签名都用「令牌 + 消息」算，如果两者
// 共用同一个消息空间，无鉴权的 /api/verify 就成了广播签名预言机：把 nonce
// 填成 "host|port|ts" 拿到的签名，正好能通过弱机的广播验签，攻击者不需要
// 令牌就能伪造一台强机。给两类消息各加一个固定前缀，任何一方签出来的值
// 都无法冒充另一方。改动需与弱机 lib/discovery.js 的验签前缀保持一致。
const (
	sigDomainBeacon = "dsh-beacon-v2|"
	sigDomainVerify = "dsh-verify-v2|"
)

// beaconSig 生成广播签名。令牌为空的机器（还没配对）不签名，
// 弱机在没有令牌时也只能选择信任 —— 那是首次配对无法避免的窗口。
func beaconSig(token, host string, port int, ts int64) string {
	if token == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(sigDomainBeacon + host + "|" + strconv.Itoa(port) + "|" + strconv.FormatInt(ts, 10)))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// openBeaconConns 为每个有 IPv4 地址的网卡开一条到"该网段广播地址"的连接。
//
// 只用 255.255.255.255 时，Windows 只会从默认路由那块网卡发出去。笔记本
// 同时插网线、连 WiFi 时，另一个网段上的弱机就永远收不到广播。
func openBeaconConns(port int) []*net.UDPConn {
	var conns []*net.UDPConn
	seen := map[string]bool{}

	add := func(addr string) {
		if seen[addr] {
			return
		}
		ua, err := net.ResolveUDPAddr("udp4", addr)
		if err != nil {
			return
		}
		c, err := net.DialUDP("udp4", nil, ua)
		if err != nil {
			return
		}
		seen[addr] = true
		conns = append(conns, c)
	}

	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipnet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				ip4 := ipnet.IP.To4()
				if ip4 == nil {
					continue
				}
				mask := ipnet.Mask
				if len(mask) != 4 {
					continue
				}
				b := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					b[i] = ip4[i] | ^mask[i]
				}
				add(fmt.Sprintf("%s:%d", b.String(), port))
			}
		}
	}

	// 兜底：万一枚举网卡失败，至少还能走全局广播
	add(fmt.Sprintf("255.255.255.255:%d", port))
	return conns
}

func startBeacon(stop <-chan struct{}) {
	var conns []*net.UDPConn
	curPort := -1

	closeConns := func() {
		for _, c := range conns {
			_ = c.Close()
		}
		conns = nil
	}
	defer closeConns()

	// rebuild 关掉旧连接、按当前网卡重新开一组。开机早于网卡就绪、或中途
	// 切换 Wi-Fi / 插拔网线时靠它恢复广播，而不是永久沉默。
	rebuild := func() {
		closeConns()
		p := cfgSnapshot().UDPPort
		curPort = p
		conns = openBeaconConns(p)
	}

	rebuild()

	send := func() {
		if len(conns) == 0 {
			return
		}
		c := cfgSnapshot()
		ts := time.Now().Unix()
		b := Beacon{
			App:        "dsh-remote",
			Host:       c.HostName,
			Port:       c.Port,
			Version:    Version,
			Permission: c.Permission,
			Busy:       jobManager.Busy(),
			TS:         ts,
			Sig:        beaconSig(c.Token, c.HostName, c.Port, ts),
		}
		raw, err := json.Marshal(b)
		if err != nil {
			return
		}
		// 每条连接最多试两次：第一次失败可能只是瞬时，两次都失败就认为
		// 这条连接已死（网卡被拔、地址失效），清空后由下面重建。
		alive := 0
		for _, conn := range conns {
			ok := false
			for attempt := 0; attempt < 2 && !ok; attempt++ {
				_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if _, err := conn.Write(raw); err == nil {
					ok = true
				}
			}
			if ok {
				alive++
			}
		}
		if alive == 0 {
			closeConns()
		}
	}

	send()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			ticks++
			// 没连接 / 端口被改 / 每 20 拍（约 60 秒）复核一次网卡清单
			if len(conns) == 0 || cfgSnapshot().UDPPort != curPort || ticks%20 == 0 {
				rebuild()
			}
			send()
		}
	}
}
