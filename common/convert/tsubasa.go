//go:build !no_tsubasa

package convert

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// tsubasaLink 是驗證通過的 tsubasa:// 連結各部分。
type tsubasaLink struct {
	host, port, password  string
	transport, obfsPrefix string
	look, sni             string
	also, via             string
}

func udpFamily(transport string) bool {
	switch transport {
	case "udp", "auto", "faketcp-auto":
		return true
	}
	return false
}

func validTsubasaAlso(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	entries := strings.Split(raw, ",")
	if len(entries) > 15 {
		return false
	}
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return false
		}
		if _, err := netip.ParseAddr(entry); err == nil {
			continue
		}
		ap, err := netip.ParseAddrPort(entry)
		if err != nil || ap.Port() == 0 {
			return false
		}
	}
	return true
}

// tsubasaPassword 還原 userinfo：整個 userinfo 都是密碼。net/url 會分別解碼
// 第一個冒號兩側，這裡把冒號接回去。
func tsubasaPassword(u *url.URL) string {
	if u.User == nil {
		return ""
	}
	pw := u.User.Username()
	if rest, ok := u.User.Password(); ok {
		pw = pw + ":" + rest
	}
	return pw
}

// checkLook 驗證 look 與 sni、obfs、transport 的搭配；look 為空時丟掉連結上
// 殘留的 sni。
func (l *tsubasaLink) checkLook() bool {
	switch l.look {
	case "":
		l.sni = ""
		return true
	case "quic":
		if l.obfsPrefix == "tls" || l.sni == "" {
			return false
		}
		return udpFamily(l.transport)
	case "tls":
		if l.obfsPrefix == "tls" || l.sni == "" {
			return false
		}
		return l.transport == "faketcp"
	default:
		return false
	}
}

func parseTsubasaLink(u *url.URL) (tsubasaLink, bool) {
	var l tsubasaLink
	var err error
	if l.host, l.port, err = net.SplitHostPort(u.Host); err != nil || l.host == "" {
		return l, false
	}
	if portNum, convErr := strconv.ParseUint(l.port, 10, 16); convErr != nil || portNum == 0 {
		return l, false
	}
	if l.password = tsubasaPassword(u); l.password == "" {
		return l, false
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return l, false
	}
	for _, name := range []string{"transport", "obfs", "look", "sni", "look-name", "also", "via"} {
		if list, present := values[name]; present && len(list) != 1 {
			return l, false
		}
	}
	l.transport = strings.ToLower(values.Get("transport"))
	switch l.transport {
	case "":
		l.transport = "udp"
	case "udp", "faketcp", "faketcp-auto", "auto":
	default:
		return l, false
	}
	l.obfsPrefix = strings.ToLower(values.Get("obfs"))
	switch l.obfsPrefix {
	case "", "none", "tls":
	default:
		return l, false
	}
	l.look = strings.ToLower(values.Get("look"))
	l.sni = values.Get("sni")
	if l.sni == "" {
		l.sni = values.Get("look-name")
	}
	if !l.checkLook() {
		return l, false
	}
	l.via = values.Get("via")
	if values.Has("via") && l.via == "" {
		return l, false
	}
	l.also = values.Get("also")
	if l.also != "" && (l.via != "" || !validTsubasaAlso(l.also) || !udpFamily(l.transport)) {
		return l, false
	}
	return l, true
}

func convertTsubasa(line string, names map[string]int) map[string]any {
	u, err := url.Parse(line)
	if err != nil {
		return nil
	}
	link, ok := parseTsubasaLink(u)
	if !ok {
		return nil
	}
	label := u.Fragment
	if label == "" {
		label = u.Host
	}
	node := map[string]any{
		"type":        "tsubasa",
		"name":        uniqueName(names, label),
		"server":      link.host,
		"port":        link.port,
		"password":    link.password,
		"obfs":        link.obfsPrefix == "tls",
		"obfs-prefix": link.obfsPrefix,
		"udp":         true,
	}
	if link.transport != "udp" {
		node["transport"] = link.transport
	}
	if link.look != "" {
		node["look"] = link.look
		node["sni"] = link.sni
	}
	if link.also != "" {
		node["also"] = link.also
	}
	if link.via != "" {
		node["via"] = link.via
	}
	return node
}
