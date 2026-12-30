package convert

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// decodeVLessAuthority decodes the part of a VLESS link between "://" and the
// parameters when it is Base64: either host:port, or id@host:port. Any other
// link is left as it is. It returns the reason why the link has to be skipped,
// or an empty string.
func decodeVLessAuthority(link *url.URL) string {
	decoded, err := tryDecodeBase64([]byte(link.Host))
	if err != nil {
		return ""
	}
	host := string(decoded)
	if at := strings.LastIndex(host, "@"); at >= 0 {
		var userInfo string
		userInfo, host = host[:at], host[at+1:]
		// Some apps encode method:id@host:port and describe TLS and the transport
		// with parameters of their own. Read as a standard link, such a node would
		// connect without TLS and send the ID in the clear.
		if strings.Contains(userInfo, ":") {
			return reasonUnsupportedParameters
		}
		id, err := url.PathUnescape(userInfo)
		if err != nil {
			return reasonInvalidCredentials
		}
		link.User = url.User(id)
	}
	link.Host = host
	return ""
}

// handleVShareLink fills proxy from a VLESS or VMess AEAD link. It returns the
// reason why the link has to be skipped, or an empty string.
func handleVShareLink(names map[string]int, url *url.URL, scheme string, proxy map[string]any) string {
	// Xray VMessAEAD / VLESS share link standard
	// https://github.com/XTLS/Xray-core/discussions/716
	query := url.Query()
	if url.Hostname() == "" {
		return reasonMissingHost
	}
	if url.Port() == "" {
		return reasonMissingPort
	}
	proxy["type"] = scheme
	proxy["server"] = url.Hostname()
	proxy["port"] = url.Port()
	proxy["uuid"] = url.User.Username()
	proxy["udp"] = true
	tls := strings.ToLower(query.Get("security"))
	if strings.HasSuffix(tls, "tls") || tls == "reality" {
		proxy["tls"] = true
		if fingerprint := query.Get("fp"); fingerprint == "" {
			proxy["client-fingerprint"] = "chrome"
		} else {
			proxy["client-fingerprint"] = fingerprint
		}
		if alpn := query.Get("alpn"); alpn != "" {
			proxy["alpn"] = strings.Split(alpn, ",")
		}
		if pcs := query.Get("pcs"); pcs != "" {
			proxy["fingerprint"] = pcs
		}
	}
	if sni := query.Get("sni"); sni != "" {
		proxy["servername"] = sni
	}
	if realityOpts := realityOptions(query); realityOpts != nil {
		proxy["reality-opts"] = realityOpts
	}

	switch query.Get("packetEncoding") {
	case "none":
	case "packet":
		proxy["packet-addr"] = true
	default:
		proxy["xudp"] = true
	}

	network := strings.ToLower(query.Get("type"))
	if network == "" {
		network = "tcp"
	}
	fakeType := strings.ToLower(query.Get("headerType"))
	if network == "tcp" && fakeType == "http" {
		network = "http"
	} else if network == "http" {
		network = "h2"
	}
	proxy["network"] = network
	switch network {
	case "tcp":
	case "http":
		headers := make(map[string]any)
		httpOpts := make(map[string]any)
		httpOpts["path"] = []string{"/"}

		if host := query.Get("host"); host != "" {
			headers["Host"] = []string{host}
		}

		if method := query.Get("method"); method != "" {
			httpOpts["method"] = method
		}

		if path := query.Get("path"); path != "" {
			httpOpts["path"] = []string{path}
		}
		httpOpts["headers"] = headers
		proxy["http-opts"] = httpOpts

	case "h2":
		h2Opts := make(map[string]any)
		h2Opts["path"] = "/"
		if path := query.Get("path"); path != "" {
			h2Opts["path"] = path
		}
		if host := query.Get("host"); host != "" {
			h2Opts["host"] = []string{host}
		}
		proxy["h2-opts"] = h2Opts

	case "ws", "httpupgrade":
		headers := make(map[string]any)
		wsOpts := make(map[string]any)
		headers["User-Agent"] = RandUserAgent()
		headers["Host"] = query.Get("host")
		wsOpts["path"] = query.Get("path")
		wsOpts["headers"] = headers
		if network == "httpupgrade" {
			proxy["network"] = "ws"
			wsOpts["v2ray-http-upgrade"] = true
		}

		if earlyData := query.Get("ed"); earlyData != "" {
			med, err := strconv.Atoi(earlyData)
			if err != nil {
				return reasonInvalidEarlyData
			}
			switch network {
			case "ws":
				wsOpts["max-early-data"] = med
				wsOpts["early-data-header-name"] = "Sec-WebSocket-Protocol"
			case "httpupgrade":
				wsOpts["v2ray-http-upgrade-fast-open"] = true
			}
		}
		if earlyDataHeader := query.Get("eh"); earlyDataHeader != "" {
			wsOpts["early-data-header-name"] = earlyDataHeader
		}

		proxy["ws-opts"] = wsOpts

	case "grpc":
		grpcOpts := make(map[string]any)
		grpcOpts["grpc-service-name"] = query.Get("serviceName")
		proxy["grpc-opts"] = grpcOpts

	case "xhttp":
		proxy["network"] = "xhttp"
		xhttpOpts := make(map[string]any)

		if path := query.Get("path"); path != "" {
			xhttpOpts["path"] = path
		}

		if host := query.Get("host"); host != "" {
			xhttpOpts["host"] = host
		}

		if mode := query.Get("mode"); mode != "" {
			xhttpOpts["mode"] = mode
		}

		if extra := query.Get("extra"); extra != "" {
			var extraMap map[string]any
			if err := json.Unmarshal([]byte(extra), &extraMap); err == nil {
				parseXHTTPExtra(extraMap, xhttpOpts)
			}
		}

		proxy["xhttp-opts"] = xhttpOpts
	}

	// Allocate the name only after validation succeeds so rejected links do
	// not consume a name slot.
	proxy["name"] = uniqueName(names, url.Fragment)
	return ""
}

// realityOptions builds reality-opts from the link parameters. It returns nil
// when the link has no REALITY public key.
func realityOptions(query url.Values) map[string]any {
	publicKey := query.Get("pbk")
	if publicKey == "" {
		return nil
	}
	opts := map[string]any{
		"public-key": publicKey,
		"short-id":   query.Get("sid"),
	}
	// Links without the parameter, or with an unknown value, keep the default.
	if enabled, err := strconv.ParseBool(query.Get("support-x25519mlkem768")); err == nil {
		opts["support-x25519mlkem768"] = enabled
	}
	return opts
}

// stringHeaders keeps the string values of a decoded JSON header object, and
// returns nil when none is left. Other values cannot be sent as written, and
// some of them would make the outbound reject the whole proxy.
func stringHeaders(value any) map[string]any {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	headers := make(map[string]any, len(object))
	for name, value := range object {
		if s, ok := value.(string); ok {
			headers[name] = s
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

// xhttpScalarString returns the string form of an xray extra JSON scalar that
// may be encoded either as a string or as a number.
func xhttpScalarString(v any) (string, bool) {
	switch val := v.(type) {
	case string:
		if val == "" {
			return "", false
		}
		return val, true
	case float64:
		return strconv.FormatInt(int64(val), 10), true
	}
	return "", false
}

// parseXHTTPExtra maps xray-core extra JSON fields to mihomo xhttp-opts fields.
func parseXHTTPExtra(extra map[string]any, opts map[string]any) {
	// xmuxToReuse converts an xmux map to mihomo reuse-settings.
	xmuxToReuse := func(xmux map[string]any) map[string]any {
		reuse := make(map[string]any)
		set := func(src, dst string) {
			if val, ok := xhttpScalarString(xmux[src]); ok {
				reuse[dst] = val
			}
		}
		set("maxConnections", "max-connections")
		set("maxConcurrency", "max-concurrency")
		set("cMaxReuseTimes", "c-max-reuse-times")
		set("hMaxRequestTimes", "h-max-request-times")
		set("hMaxReusableSecs", "h-max-reusable-secs")
		if s, ok := xhttpScalarString(xmux["hKeepAlivePeriod"]); ok {
			if v, err := strconv.Atoi(s); err == nil {
				reuse["h-keep-alive-period"] = v
			}
		}
		return reuse
	}

	if headers := stringHeaders(extra["headers"]); headers != nil {
		opts["headers"] = headers
	}

	if v, ok := extra["noGRPCHeader"].(bool); ok && v {
		opts["no-grpc-header"] = true
	}

	if v, ok := xhttpScalarString(extra["xPaddingBytes"]); ok {
		opts["x-padding-bytes"] = v
	}

	if v, ok := extra["xPaddingObfsMode"].(bool); ok {
		opts["x-padding-obfs-mode"] = v
	}

	if v, ok := extra["xPaddingKey"].(string); ok && v != "" {
		opts["x-padding-key"] = v
	}

	if v, ok := extra["xPaddingHeader"].(string); ok && v != "" {
		opts["x-padding-header"] = v
	}

	if v, ok := extra["xPaddingPlacement"].(string); ok && v != "" {
		opts["x-padding-placement"] = v
	}

	if v, ok := extra["xPaddingMethod"].(string); ok && v != "" {
		opts["x-padding-method"] = v
	}

	if v, ok := extra["uplinkHTTPMethod"].(string); ok && v != "" {
		opts["uplink-http-method"] = v
	} else if v, ok := extra["uplinkHttpMethod"].(string); ok && v != "" {
		opts["uplink-http-method"] = v
	}

	if v, ok := extra["sessionIDPlacement"].(string); ok && v != "" {
		opts["session-placement"] = v
	} else if v, ok := extra["sessionPlacement"].(string); ok && v != "" {
		opts["session-placement"] = v
	}

	if v, ok := extra["sessionIDKey"].(string); ok && v != "" {
		opts["session-key"] = v
	} else if v, ok := extra["sessionKey"].(string); ok && v != "" {
		opts["session-key"] = v
	}

	if v, ok := extra["sessionIDTable"].(string); ok && v != "" {
		opts["session-table"] = v
	}

	if v, ok := extra["sessionIDLength"].(string); ok && v != "" {
		opts["session-length"] = v
	} else if v, ok := extra["sessionIDLength"].(float64); ok {
		opts["session-length"] = strconv.FormatInt(int64(v), 10)
	}

	if v, ok := extra["seqPlacement"].(string); ok && v != "" {
		opts["seq-placement"] = v
	}

	if v, ok := extra["seqKey"].(string); ok && v != "" {
		opts["seq-key"] = v
	}

	if v, ok := extra["uplinkDataPlacement"].(string); ok && v != "" {
		opts["uplink-data-placement"] = v
	}

	if v, ok := extra["uplinkDataKey"].(string); ok && v != "" {
		opts["uplink-data-key"] = v
	}

	if v, ok := xhttpScalarString(extra["uplinkChunkSize"]); ok {
		opts["uplink-chunk-size"] = v
	}

	if v, ok := xhttpScalarString(extra["scMaxEachPostBytes"]); ok {
		opts["sc-max-each-post-bytes"] = v
	}

	if v, ok := xhttpScalarString(extra["scMinPostsIntervalMs"]); ok {
		opts["sc-min-posts-interval-ms"] = v
	}

	// xmux in root extra → reuse-settings
	if xmuxAny, ok := extra["xmux"].(map[string]any); ok && len(xmuxAny) > 0 {
		if reuse := xmuxToReuse(xmuxAny); len(reuse) > 0 {
			opts["reuse-settings"] = reuse
		}
	}

	if dsAny, ok := extra["downloadSettings"].(map[string]any); ok {
		ds := make(map[string]any)

		if addr, ok := dsAny["address"].(string); ok && addr != "" {
			ds["server"] = addr
		}

		if port, ok := dsAny["port"].(float64); ok {
			ds["port"] = int(port)
		}

		sec := ""
		if s, ok := dsAny["security"].(string); ok {
			sec = strings.ToLower(s)
		}

		if sec == "tls" || sec == "reality" {
			ds["tls"] = true

			if tlsAny, ok := dsAny["tlsSettings"].(map[string]any); ok {
				if sn, ok := tlsAny["serverName"].(string); ok && sn != "" {
					ds["servername"] = sn
				}
				if fp, ok := tlsAny["fingerprint"].(string); ok && fp != "" {
					ds["client-fingerprint"] = fp
				}
				if alpnAny, ok := tlsAny["alpn"].([]any); ok && len(alpnAny) > 0 {
					alpnList := make([]string, 0, len(alpnAny))
					for _, a := range alpnAny {
						if s, ok := a.(string); ok {
							alpnList = append(alpnList, s)
						}
					}
					if len(alpnList) > 0 {
						ds["alpn"] = alpnList
					}
				}
				if v, ok := tlsAny["allowInsecure"].(bool); ok && v {
					ds["skip-cert-verify"] = true
				}
			}

			if sec == "reality" {
				if realityAny, ok := dsAny["realitySettings"].(map[string]any); ok {
					realityOpts := make(map[string]any)
					if pk, ok := realityAny["publicKey"].(string); ok && pk != "" {
						realityOpts["public-key"] = pk
					}
					if sid, ok := realityAny["shortId"].(string); ok && sid != "" {
						realityOpts["short-id"] = sid
					}
					if len(realityOpts) > 0 {
						ds["reality-opts"] = realityOpts
					}
				}
			}
		}

		if xhttpAny, ok := dsAny["xhttpSettings"].(map[string]any); ok {
			if path, ok := xhttpAny["path"].(string); ok && path != "" {
				ds["path"] = path
			}
			if host, ok := xhttpAny["host"].(string); ok && host != "" {
				ds["host"] = host
			}
			// Without headers of its own, the download side uses the upload headers.
			if headers := stringHeaders(xhttpAny["headers"]); headers != nil {
				ds["headers"] = headers
			}

			// xmux inside downloadSettings.xhttpSettings.extra → download-settings.reuse-settings
			if dsExtraAny, ok := xhttpAny["extra"].(map[string]any); ok {
				if xmuxAny, ok := dsExtraAny["xmux"].(map[string]any); ok && len(xmuxAny) > 0 {
					if reuse := xmuxToReuse(xmuxAny); len(reuse) > 0 {
						ds["reuse-settings"] = reuse
					}
				}
			}
		}

		if len(ds) > 0 {
			opts["download-settings"] = ds
		}
	}
}

func buildRealmOpts(serverURL, token, realmID string, stunServers []string) map[string]any {
	opts := map[string]any{"enable": true, "server-url": serverURL}
	if token != "" {
		opts["token"] = token
	}
	if realmID != "" {
		opts["realm-id"] = realmID
	}
	if len(stunServers) > 0 {
		opts["stun-servers"] = stunServers
	}
	return opts
}

func splitHysteria2Ports(line string) (string, string) {
	i := strings.Index(line, "://")
	if i < 0 {
		return line, ""
	}
	head, rest := line[:i+3], line[i+3:]
	auth, tail := rest, ""
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		auth, tail = rest[:j], rest[j:]
	}
	userinfo := ""
	if at := strings.LastIndex(auth, "@"); at >= 0 {
		userinfo, auth = auth[:at+1], auth[at+1:]
	}
	colon := -1
	if strings.HasPrefix(auth, "[") {
		// Bracketed IPv6 literal: the port separator is the ':' right after ']'.
		if end := strings.Index(auth, "]"); end >= 0 && end+1 < len(auth) && auth[end+1] == ':' {
			colon = end + 1
		}
	} else {
		colon = strings.LastIndex(auth, ":")
	}
	if colon < 0 {
		return line, ""
	}
	host, ports := auth[:colon], auth[colon+1:]
	if !strings.ContainsAny(ports, ",-") {
		return line, ""
	}
	first := ports
	if k := strings.IndexAny(ports, ",-"); k >= 0 {
		first = ports[:k]
	}
	if first == "" {
		return line, ""
	}
	return head + userinfo + host + ":" + first + tail, ports
}
