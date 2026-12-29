package convert

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// ConvertsV2Ray convert V2Ray subscribe proxies data to mihomo proxies config.
// Lines that cannot be converted are skipped and logged.
func ConvertsV2Ray(buf []byte) ([]map[string]any, error) {
	proxies, skipped, err := ConvertsV2RayWithReport(buf)
	logSkipped(skipped)
	return proxies, err
}

// ConvertsV2RayWithReport converts like ConvertsV2Ray and also returns the lines
// that were skipped, in document order. The report is returned together with
// the error when no line could be converted. It does not log anything.
func ConvertsV2RayWithReport(buf []byte) ([]map[string]any, []Skipped, error) {
	data := DecodeBase64(buf)

	arr := strings.Split(string(data), "\n")

	proxies := make([]map[string]any, 0, len(arr))
	names := make(map[string]int, 200)
	var skipped []Skipped

	for index, line := range arr {
		line = strings.TrimRight(line, " \r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}

		scheme, body, found := strings.Cut(line, "://")
		skip := func(reason string) {
			skipped = append(skipped, Skipped{Line: index + 1, Scheme: scheme, Reason: reason})
		}
		if !found {
			scheme = ""
			skip(reasonMissingScheme)
			continue
		}

		scheme = strings.ToLower(scheme)
		if !validScheme(scheme) {
			scheme = ""
			skip(reasonInvalidScheme)
			continue
		}

		switch scheme {
		case "hysteria":
			urlHysteria, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}

			query := urlHysteria.Query()
			name := uniqueName(names, urlHysteria.Fragment)
			hysteria := make(map[string]any, 20)

			hysteria["name"] = name
			hysteria["type"] = scheme
			hysteria["server"] = urlHysteria.Hostname()
			hysteria["port"] = urlHysteria.Port()
			hysteria["sni"] = query.Get("peer")
			hysteria["obfs"] = query.Get("obfs")
			if alpn := query.Get("alpn"); alpn != "" {
				hysteria["alpn"] = strings.Split(alpn, ",")
			}
			hysteria["auth_str"] = query.Get("auth")
			hysteria["protocol"] = query.Get("protocol")
			up := query.Get("up")
			down := query.Get("down")
			if up == "" {
				up = query.Get("upmbps")
			}
			if down == "" {
				down = query.Get("downmbps")
			}
			hysteria["down"] = down
			hysteria["up"] = up
			hysteria["skip-cert-verify"], _ = strconv.ParseBool(query.Get("insecure"))

			proxies = append(proxies, hysteria)

		case "hysteria2", "hy2", "hysteria2+realm", "hy2+realm":
			realmMode := strings.HasSuffix(scheme, "+realm")
			hopLine, ports := splitHysteria2Ports(line)
			urlHysteria2, err := url.Parse(hopLine)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}

			query := urlHysteria2.Query()
			name := uniqueName(names, urlHysteria2.Fragment)
			hysteria2 := make(map[string]any, 20)

			hysteria2["name"] = name
			hysteria2["type"] = "hysteria2"
			hysteria2["server"] = urlHysteria2.Hostname()
			if port := urlHysteria2.Port(); port != "" {
				hysteria2["port"] = port
			} else {
				hysteria2["port"] = "443"
			}
			if ports != "" {
				hysteria2["ports"] = ports
			}
			hysteria2["obfs"] = query.Get("obfs")
			hysteria2["obfs-password"] = query.Get("obfs-password")
			hysteria2["sni"] = query.Get("sni")
			hysteria2["skip-cert-verify"], _ = strconv.ParseBool(query.Get("insecure"))
			if alpn := query.Get("alpn"); alpn != "" {
				hysteria2["alpn"] = strings.Split(alpn, ",")
			}
			hysteria2["fingerprint"] = query.Get("pinSHA256")
			hysteria2["down"] = query.Get("down")
			hysteria2["up"] = query.Get("up")
			if realmMode {
				token, _ := url.PathUnescape(urlHysteria2.User.String())
				realmID, _ := url.PathUnescape(strings.TrimPrefix(urlHysteria2.EscapedPath(), "/"))
				hysteria2["realm-opts"] = buildRealmOpts("https://"+urlHysteria2.Host, token, realmID, query["stun"])
				if auth := query.Get("auth"); auth != "" {
					hysteria2["password"] = auth
				}
			} else if auth := urlHysteria2.User.String(); auth != "" {
				// URI userinfo is percent-encoded; authentication expects the original bytes.
				password, err := url.PathUnescape(auth)
				if err != nil {
					skip(reasonInvalidCredentials)
					continue
				}
				hysteria2["password"] = password
			}

			proxies = append(proxies, hysteria2)

		case "tsubasa":
			node := convertTsubasa(line, names)
			if node == nil {
				skip(reasonUnsupportedParameters)
				continue
			}
			proxies = append(proxies, node)

		case "tuic":
			// A temporary unofficial TUIC share link standard
			// Modified from https://github.com/daeuniverse/dae/discussions/182
			// Changes:
			//   1. Support TUICv4, just replace uuid:password with token
			//   2. Remove `allow_insecure` field
			urlTUIC, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}
			query := urlTUIC.Query()

			tuic := make(map[string]any, 20)
			tuic["name"] = uniqueName(names, urlTUIC.Fragment)
			tuic["type"] = scheme
			tuic["server"] = urlTUIC.Hostname()
			tuic["port"] = urlTUIC.Port()
			tuic["udp"] = true
			password, v5 := urlTUIC.User.Password()
			if v5 {
				tuic["uuid"] = urlTUIC.User.Username()
				tuic["password"] = password
			} else {
				tuic["token"] = urlTUIC.User.Username()
			}
			if cc := query.Get("congestion_control"); cc != "" {
				tuic["congestion-controller"] = cc
			}
			if alpn := query.Get("alpn"); alpn != "" {
				tuic["alpn"] = strings.Split(alpn, ",")
			}
			if sni := query.Get("sni"); sni != "" {
				tuic["sni"] = sni
			}
			if query.Get("disable_sni") == "1" {
				tuic["disable-sni"] = true
			}
			if udpRelayMode := query.Get("udp_relay_mode"); udpRelayMode != "" {
				tuic["udp-relay-mode"] = udpRelayMode
			}

			proxies = append(proxies, tuic)

		case "trojan":
			urlTrojan, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}

			query := urlTrojan.Query()

			name := uniqueName(names, urlTrojan.Fragment)
			trojan := make(map[string]any, 20)

			trojan["name"] = name
			trojan["type"] = scheme
			trojan["server"] = urlTrojan.Hostname()
			trojan["port"] = urlTrojan.Port()
			trojan["password"] = urlTrojan.User.Username()
			trojan["udp"] = true
			trojan["skip-cert-verify"], _ = strconv.ParseBool(query.Get("allowInsecure"))

			if sni := query.Get("sni"); sni != "" {
				trojan["sni"] = sni
			}
			if alpn := query.Get("alpn"); alpn != "" {
				trojan["alpn"] = strings.Split(alpn, ",")
			}

			network := strings.ToLower(query.Get("type"))
			if network != "" {
				trojan["network"] = network
			}

			switch network {
			case "ws", "httpupgrade":
				headers := make(map[string]any)
				wsOpts := make(map[string]any)

				headers["User-Agent"] = RandUserAgent()
				if host := query.Get("host"); host != "" {
					headers["Host"] = host
				}

				wsOpts["path"] = query.Get("path")
				wsOpts["headers"] = headers
				if network == "httpupgrade" {
					trojan["network"] = "ws"
					wsOpts["v2ray-http-upgrade"] = true
				}

				trojan["ws-opts"] = wsOpts

			case "grpc":
				grpcOpts := make(map[string]any)
				grpcOpts["grpc-service-name"] = query.Get("serviceName")
				trojan["grpc-opts"] = grpcOpts
			}

			if fingerprint := query.Get("fp"); fingerprint == "" {
				trojan["client-fingerprint"] = "chrome"
			} else {
				trojan["client-fingerprint"] = fingerprint
			}

			if pcs := query.Get("pcs"); pcs != "" {
				trojan["fingerprint"] = pcs
			}

			proxies = append(proxies, trojan)

		case "vless":
			urlVLess, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}
			if reason := decodeVLessAuthority(urlVLess); reason != "" {
				skip(reason)
				continue
			}
			query := urlVLess.Query()
			vless := make(map[string]any, 20)
			if reason := handleVShareLink(names, urlVLess, scheme, vless); reason != "" {
				skip(reason)
				continue
			}
			if flow := query.Get("flow"); flow != "" {
				vless["flow"] = strings.ToLower(flow)
			}
			if encryption := query.Get("encryption"); encryption != "" {
				vless["encryption"] = encryption
			}
			proxies = append(proxies, vless)

		case "vmess":
			// V2RayN-styled share link
			// https://github.com/2dust/v2rayN/wiki/%E5%88%86%E4%BA%AB%E9%93%BE%E6%8E%A5%E6%A0%BC%E5%BC%8F%E8%AF%B4%E6%98%8E(ver-2)
			dcBuf, err := tryDecodeBase64([]byte(body))
			if err != nil {
				// Xray VMessAEAD share link
				urlVMess, err := url.Parse(line)
				if err != nil {
					skip(reasonMalformedLink)
					continue
				}
				query := urlVMess.Query()
				vmess := make(map[string]any, 20)
				if reason := handleVShareLink(names, urlVMess, scheme, vmess); reason != "" {
					skip(reason)
					continue
				}
				vmess["alterId"] = 0
				vmess["cipher"] = "auto"
				if encryption := query.Get("encryption"); encryption != "" {
					vmess["cipher"] = encryption
				}
				proxies = append(proxies, vmess)
				continue
			}

			jsonDc := json.NewDecoder(bytes.NewReader(dcBuf))
			values := make(map[string]any, 20)

			if jsonDc.Decode(&values) != nil {
				skip(reasonInvalidJSON)
				continue
			}
			tempName, ok := values["ps"].(string)
			if !ok {
				skip(reasonMissingName)
				continue
			}
			name := uniqueName(names, tempName)
			vmess := make(map[string]any, 20)

			vmess["name"] = name
			vmess["type"] = scheme
			vmess["server"] = values["add"]
			vmess["port"] = values["port"]
			vmess["uuid"] = values["id"]
			if alterId, ok := values["aid"]; ok {
				vmess["alterId"] = alterId
			} else {
				vmess["alterId"] = 0
			}
			vmess["udp"] = true
			vmess["xudp"] = true
			vmess["tls"] = false
			vmess["skip-cert-verify"] = false

			vmess["cipher"] = "auto"
			if cipher, ok := values["scy"].(string); ok && cipher != "" {
				vmess["cipher"] = cipher
			}

			if sni, ok := values["sni"].(string); ok && sni != "" {
				vmess["servername"] = sni
			}

			network, ok := values["net"].(string)
			if ok {
				network = strings.ToLower(network)
				if values["type"] == "http" {
					network = "http"
				} else if network == "http" {
					network = "h2"
				}
				vmess["network"] = network
			}

			tls, ok := values["tls"].(string)
			if ok {
				tls = strings.ToLower(tls)
				if strings.HasSuffix(tls, "tls") {
					vmess["tls"] = true
				}
				if alpn, ok := values["alpn"].(string); ok {
					vmess["alpn"] = strings.Split(alpn, ",")
				}
			}

			switch network {
			case "http":
				headers := make(map[string]any)
				httpOpts := make(map[string]any)
				if host, ok := values["host"].(string); ok && host != "" {
					headers["Host"] = []string{host}
				}
				httpOpts["path"] = []string{"/"}
				if path, ok := values["path"].(string); ok && path != "" {
					httpOpts["path"] = []string{path}
				}
				httpOpts["headers"] = headers

				vmess["http-opts"] = httpOpts

			case "h2":
				h2Opts := make(map[string]any)
				h2Opts["path"] = "/"
				if path, ok := values["path"].(string); ok && path != "" {
					h2Opts["path"] = path
				}
				if host, ok := values["host"].(string); ok && host != "" {
					h2Opts["host"] = []string{host}
				}
				vmess["h2-opts"] = h2Opts

			case "ws", "httpupgrade":
				headers := make(map[string]any)
				wsOpts := make(map[string]any)
				wsOpts["path"] = "/"
				if network == "httpupgrade" {
					vmess["network"] = "ws"
					wsOpts["v2ray-http-upgrade"] = true
				}
				if host, ok := values["host"].(string); ok && host != "" {
					headers["Host"] = host
				}
				if path, ok := values["path"].(string); ok && path != "" {
					path := path
					pathURL, err := url.Parse(path)
					if err == nil {
						query := pathURL.Query()
						if earlyData := query.Get("ed"); earlyData != "" {
							med, err := strconv.Atoi(earlyData)
							if err == nil {
								switch network {
								case "ws":
									wsOpts["max-early-data"] = med
									wsOpts["early-data-header-name"] = "Sec-WebSocket-Protocol"
								case "httpupgrade":
									wsOpts["v2ray-http-upgrade-fast-open"] = true
								}
								query.Del("ed")
								pathURL.RawQuery = query.Encode()
								path = pathURL.String()
							}
						}
						if earlyDataHeader := query.Get("eh"); earlyDataHeader != "" {
							wsOpts["early-data-header-name"] = earlyDataHeader
						}
					}
					wsOpts["path"] = path
				}
				wsOpts["headers"] = headers
				vmess["ws-opts"] = wsOpts

			case "grpc":
				grpcOpts := make(map[string]any)
				grpcOpts["grpc-service-name"] = values["path"]
				vmess["grpc-opts"] = grpcOpts
			}

			proxies = append(proxies, vmess)

		case "ss":
			urlSS, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}

			fragment := urlSS.Fragment
			if urlSS.Port() == "" {
				// Legacy ss://BASE64(method:password@host:port)#tag links.
				dcBuf, err := TryDecodeBase64(urlSS.Host)
				if err != nil {
					skip(reasonInvalidBase64)
					continue
				}

				urlSS, err = url.Parse("ss://" + string(dcBuf))
				if err != nil {
					skip(reasonMalformedLink)
					continue
				}
				if urlSS.Port() == "" {
					skip(reasonMissingPort)
					continue
				}
			}

			var (
				cipherRaw = urlSS.User.Username()
				cipher    = cipherRaw
				password  string
				found     bool
			)
			if password, found = urlSS.User.Password(); !found {
				// SIP002: the userinfo is base64(method:password), either
				// standard or URL-safe with optional padding.
				dcBuf, err := TryDecodeBase64(cipherRaw)
				if err != nil {
					skip(reasonInvalidCredentials)
					continue
				}
				cipher, password, found = strings.Cut(string(dcBuf), ":")
				if !found || VerifyMethod(cipher, password) != nil {
					skip(reasonInvalidCredentials)
					continue
				}
			}

			ss := make(map[string]any, 10)

			ss["name"] = uniqueName(names, fragment)
			ss["type"] = scheme
			ss["server"] = urlSS.Hostname()
			ss["port"] = urlSS.Port()
			ss["cipher"] = cipher
			ss["password"] = password
			query := urlSS.Query()
			ss["udp"] = true
			if query.Get("udp-over-tcp") == "true" || query.Get("uot") == "1" {
				ss["udp-over-tcp"] = true
			}
			plugin := query.Get("plugin")
			if strings.Contains(plugin, ";") {
				pluginInfo, _ := url.ParseQuery("pluginName=" + strings.ReplaceAll(plugin, ";", "&"))
				pluginName := pluginInfo.Get("pluginName")
				if strings.Contains(pluginName, "obfs") {
					ss["plugin"] = "obfs"
					ss["plugin-opts"] = map[string]any{
						"mode": pluginInfo.Get("obfs"),
						"host": pluginInfo.Get("obfs-host"),
					}
				} else if strings.Contains(pluginName, "v2ray-plugin") {
					mode := pluginInfo.Get("mode")
					if mode == "" {
						mode = pluginInfo.Get("obfs")
					}
					host := pluginInfo.Get("host")
					if host == "" {
						host = pluginInfo.Get("obfs-host")
					}
					ss["plugin"] = "v2ray-plugin"
					ss["plugin-opts"] = map[string]any{
						"mode": mode,
						"host": host,
						"path": pluginInfo.Get("path"),
						"tls":  strings.Contains(plugin, "tls"),
					}
				}
			}

			proxies = append(proxies, ss)

		case "ssr":
			dcBuf, err := TryDecodeBase64(body)
			if err != nil {
				skip(reasonInvalidBase64)
				continue
			}

			// ssr://host:port:protocol:method:obfs:urlsafebase64pass/?obfsparam=urlsafebase64param&protoparam=urlsafebase64param&remarks=urlsafebase64remarks&group=urlsafebase64group&udpport=0&uot=1

			before, after, ok := strings.Cut(string(dcBuf), "/?")
			if !ok {
				skip(reasonMalformedLink)
				continue
			}

			beforeArr := strings.Split(before, ":")

			if len(beforeArr) != 6 {
				skip(reasonMalformedLink)
				continue
			}

			host := beforeArr[0]
			port := beforeArr[1]
			protocol := beforeArr[2]
			method := beforeArr[3]
			obfs := beforeArr[4]
			password := decodeUrlSafe(urlSafe(beforeArr[5]))

			query, err := url.ParseQuery(urlSafe(after))
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}

			remarks := decodeUrlSafe(query.Get("remarks"))
			name := uniqueName(names, remarks)

			obfsParam := decodeUrlSafe(query.Get("obfsparam"))
			protocolParam := decodeUrlSafe(query.Get("protoparam"))

			ssr := make(map[string]any, 20)

			ssr["name"] = name
			ssr["type"] = scheme
			ssr["server"] = host
			ssr["port"] = port
			ssr["cipher"] = method
			ssr["password"] = password
			ssr["obfs"] = obfs
			ssr["protocol"] = protocol
			ssr["udp"] = true

			if obfsParam != "" {
				ssr["obfs-param"] = obfsParam
			}

			if protocolParam != "" {
				ssr["protocol-param"] = protocolParam
			}

			proxies = append(proxies, ssr)

		case "socks", "socks5", "socks5h", "http", "https":
			link, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}
			server := link.Hostname()
			if server == "" {
				skip(reasonMissingHost)
				continue
			}
			portStr := link.Port()
			if portStr == "" {
				skip(reasonMissingPort)
				continue
			}
			remarks := link.Fragment
			if remarks == "" {
				remarks = fmt.Sprintf("%s:%s", server, portStr)
			}
			name := uniqueName(names, remarks)
			var username, password string
			if link.User != nil {
				username = link.User.Username()
				if pwd, ok := link.User.Password(); ok {
					password = pwd
				} else if decoded, err := TryDecodeBase64(link.User.String()); err == nil {
					// Some share links base64-encode the whole user:pass userinfo.
					if u, p, ok := strings.Cut(string(decoded), ":"); ok {
						username, password = u, p
					}
				}
			}
			socks := make(map[string]any, 10)
			socks["name"] = name
			socks["type"] = func() string {
				switch scheme {
				case "socks", "socks5", "socks5h":
					return "socks5"
				case "http", "https":
					return "http"
				}
				return scheme
			}()
			socks["server"] = server
			socks["port"] = portStr
			socks["username"] = username
			socks["password"] = password
			socks["skip-cert-verify"] = true
			if scheme == "https" {
				socks["tls"] = true
			}

			proxies = append(proxies, socks)

		case "anytls":
			// https://github.com/anytls/anytls-go/blob/main/docs/uri_scheme.md
			link, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}
			// AnyTLS authenticates with a password only, so a user name is dropped.
			password, exist := link.User.Password()
			if !exist {
				password = link.User.Username()
			}
			query := link.Query()
			server := link.Hostname()
			if server == "" {
				skip(reasonMissingHost)
				continue
			}
			portStr := link.Port()
			if portStr == "" {
				skip(reasonMissingPort)
				continue
			}
			insecure, sni := query.Get("insecure"), query.Get("sni")
			insecureBool := insecure == "1"
			fingerprint := query.Get("hpkp")

			remarks := link.Fragment
			if remarks == "" {
				remarks = fmt.Sprintf("%s:%s", server, portStr)
			}
			name := uniqueName(names, remarks)
			anytls := make(map[string]any, 10)
			anytls["name"] = name
			anytls["type"] = "anytls"
			anytls["server"] = server
			anytls["port"] = portStr
			anytls["password"] = password
			anytls["sni"] = sni
			anytls["fingerprint"] = fingerprint
			anytls["skip-cert-verify"] = insecureBool
			anytls["udp"] = true
			if query.Get("security") == "reality" {
				realityOpts := realityOptions(query)
				if realityOpts == nil {
					skip(reasonMissingRealityKey)
					continue
				}
				anytls["reality-opts"] = realityOpts
				clientFingerprint := query.Get("fp")
				if clientFingerprint == "" {
					clientFingerprint = "chrome"
				}
				anytls["client-fingerprint"] = clientFingerprint
			}

			proxies = append(proxies, anytls)

		case "mierus":
			urlMieru, err := url.Parse(line)
			if err != nil {
				skip(reasonMalformedLink)
				continue
			}

			query := urlMieru.Query()

			server := urlMieru.Hostname()
			if server == "" {
				skip(reasonMissingHost)
				continue
			}
			username := urlMieru.User.Username()
			password, _ := urlMieru.User.Password()

			baseName := urlMieru.Fragment
			if baseName == "" {
				baseName = query.Get("profile")
			}
			if baseName == "" {
				baseName = server
			}

			multiplexing := query.Get("multiplexing")
			handshakeMode := query.Get("handshake-mode")
			trafficPattern := query.Get("traffic-pattern")

			portList := query["port"]
			protocolList := query["protocol"]
			if len(portList) == 0 || len(portList) != len(protocolList) {
				skip(reasonPortProtocolMismatch)
				continue
			}

			invalidPort := false
			for i, port := range portList {
				protocol := protocolList[i]
				name := uniqueName(names, fmt.Sprintf("%s:%s/%s", baseName, port, protocol))

				mieru := make(map[string]any, 15)
				mieru["name"] = name
				mieru["type"] = "mieru"
				mieru["server"] = server
				mieru["transport"] = protocol
				mieru["udp"] = true
				mieru["username"] = username
				mieru["password"] = password

				if strings.Contains(port, "-") {
					mieru["port-range"] = port
				} else {
					portNum, err := strconv.Atoi(port)
					if err != nil {
						invalidPort = true
						continue
					}
					mieru["port"] = portNum
				}

				if multiplexing != "" {
					mieru["multiplexing"] = multiplexing
				}
				if handshakeMode != "" {
					mieru["handshake-mode"] = handshakeMode
				}
				if trafficPattern != "" {
					mieru["traffic-pattern"] = trafficPattern
				}

				proxies = append(proxies, mieru)
			}
			if invalidPort {
				skip(reasonInvalidPort)
			}

		default:
			skip(reasonUnsupportedScheme)
		}
	}

	if len(proxies) == 0 {
		return nil, skipped, fmt.Errorf("convert v2ray subscribe error: format invalid")
	}

	return proxies, skipped, nil
}

func uniqueName(names map[string]int, name string) string {
	index, ok := names[name]
	if !ok {
		names[name] = 0
		return name
	}
	for {
		index++
		candidate := fmt.Sprintf("%s-%02d", name, index)
		if _, exists := names[candidate]; !exists {
			names[name] = index
			names[candidate] = 0
			return candidate
		}
	}
}
