//go:build !no_tsubasa

package convert

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

func validTsubasaAlso(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 15 {
		return false
	}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return false
		}
		if _, err := netip.ParseAddr(part); err != nil {
			if ap, err := netip.ParseAddrPort(part); err != nil || ap.Port() == 0 {
				return false
			}
		}
	}
	return true
}

func convertTsubasa(line string, names map[string]int) map[string]any {
	u, err := url.Parse(line)
	if err != nil {
		return nil
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" {
		return nil
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil
	}

	// 整个 userinfo 都是密码。net/url 已解码转义，只需还原分隔冒号。
	password := u.User.Username()
	if tail, ok := u.User.Password(); ok {
		password += ":" + tail
	}
	if password == "" {
		return nil
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil
	}
	for _, k := range []string{"transport", "obfs", "look", "sni", "look-name", "also", "via"} {
		if v, ok := query[k]; ok && len(v) != 1 {
			return nil
		}
	}

	transport := strings.ToLower(query.Get("transport"))
	switch transport {
	case "", "udp":
		transport = "udp"
	case "faketcp", "faketcp-auto", "auto":
	default:
		return nil
	}
	prefix := strings.ToLower(query.Get("obfs"))
	if query.Has("obfs") && prefix != "" && prefix != "none" && prefix != "tls" {
		return nil
	}
	obfs := prefix == "tls"

	look := strings.ToLower(query.Get("look"))
	sni := query.Get("sni")
	if sni == "" {
		sni = query.Get("look-name")
	}
	switch look {
	case "":
		sni = "" // upstream links may retain a look's sni after look is cleared
	case "quic":
		if obfs || sni == "" {
			return nil
		}
		if transport != "udp" && transport != "auto" && transport != "faketcp-auto" {
			return nil
		}
	case "tls":
		if obfs || sni == "" {
			return nil
		}
		if transport != "faketcp" {
			return nil
		}
	default:
		return nil
	}

	via := query.Get("via")
	if query.Has("via") && via == "" {
		return nil
	}
	also := query.Get("also")
	if also != "" {
		if via != "" || !validTsubasaAlso(also) || (transport != "udp" && transport != "auto" && transport != "faketcp-auto") {
			return nil
		}
	}

	name := u.Fragment
	if name == "" {
		name = u.Host
	}
	node := map[string]any{
		"type":        "tsubasa",
		"name":        uniqueName(names, name),
		"server":      host,
		"port":        port,
		"password":    password,
		"obfs":        obfs,
		"obfs-prefix": prefix,
		"udp":         true,
	}
	if transport != "udp" {
		node["transport"] = transport
	}
	if look != "" {
		node["look"] = look
		node["sni"] = sni
	}
	if also != "" {
		node["also"] = also
	}
	if via != "" {
		node["via"] = via
	}
	return node
}
