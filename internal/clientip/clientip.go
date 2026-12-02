// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

// Package clientip resolves the identity of an HTTP client from transport data.
//
// It owns the default resolution policy — scan the monitored IP headers left to
// right, prefer the first globally-routable address, fall back to the remote
// address — and is the only place that policy lives. Integrations that know a
// trustworthy address pass it across the instrumentation boundary instead.
package clientip

import (
	"net"
	"net/netip"
	"net/textproto"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// resolveWith returns the first public IP address found in the given headers. If
// none is present, it returns the first valid IP address present, possibly
// being a local IP address. The remote address, when valid, is used as fallback
// when no IP address has been found at all.
//
// [Resolve] is the entry point callers use; this variant exists so the policy
// can be exercised against an explicit header list.
func resolveWith(hdrs map[string][]string, hasCanonicalHeaders bool, remoteAddr string, monitoredHeaders []string) (remoteIP, clientIP netip.Addr) {
	var foundIP netip.Addr
headersLoop:
	for _, headerName := range monitoredHeaders {
		if hasCanonicalHeaders {
			headerName = textproto.CanonicalMIMEHeaderKey(headerName)
		}

		headerValues, exists := hdrs[headerName]
		if !exists {
			continue
		}

		isForwarded := strings.EqualFold(headerName, "forwarded")
		ips := make([]string, 0, len(headerValues))
		for _, headerValue := range headerValues {
			if isForwarded {
				ips = append(ips, parseForwardedHeader(headerValue)...)
			} else {
				for headerValue != "" {
					var ip string
					ip, headerValue, _ = strings.Cut(headerValue, ",")
					ips = append(ips, ip)
				}
			}
		}

		for _, ipstr := range ips {
			ip := parseIP(strings.TrimSpace(ipstr))
			if !ip.IsValid() {
				continue
			}
			if !foundIP.IsValid() {
				foundIP = ip
			}
			if isGlobalIP(ip) {
				foundIP = ip
				break headersLoop
			}
		}
	}

	if ip := parseIP(remoteAddr); ip.IsValid() {
		remoteIP = ip
		clientIP = ip
	}

	if foundIP.IsValid() && !isGlobalIP(remoteIP) || isGlobalIP(foundIP) {
		clientIP = foundIP
	}

	return remoteIP, clientIP
}

// parseForwardedHeader parses the value of the `Forwarded` header according to
// RFC 7239, returning the values of all `for` directives it contains, in the
// order they appear. Values may not always be IP addresses; but those values
// that are will have any quoting and port information removed.
//
// If the value is found to be syntactically incorrect, a null slice is returned.
//
// See: https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Forwarded
// See: https://www.rfc-editor.org/rfc/rfc7239
func parseForwardedHeader(value string) []string {
	const (
		stateKey = iota
		stateTokenValue
		stateQuotedValue
		stateQuotedEscape
	)

	result := make([]string, 0, 3)
	state := stateKey

	keyStart := -1
	valStart := -1
	isForKey := false
	hasEscape := false

	var escapeBuf strings.Builder

	for i := 0; i < len(value); i++ {
		c := value[i]

		switch state {
		case stateKey:
			switch {
			case c == '=' && keyStart >= 0:
				keyLen := i - keyStart
				isForKey = keyLen == 3 &&
					(value[keyStart]|0x20) == 'f' &&
					(value[keyStart+1]|0x20) == 'o' &&
					(value[keyStart+2]|0x20) == 'r'
				keyStart = -1
				i++
				if i >= len(value) {
					log.Debug("invalid Forwarded header: unexpected end of input after '='")
					return nil
				}
				c = value[i]
				if c == '"' {
					valStart = i + 1
					hasEscape = false
					state = stateQuotedValue
				} else if internal.IsHTTPTokenChar(c) {
					valStart = i
					state = stateTokenValue
				} else {
					log.Debug("invalid Forwarded header: unexpected character %q at start of value", c)
					return nil
				}
			case internal.IsHTTPTokenChar(c):
				if keyStart < 0 {
					keyStart = i
				}
			case isOWS(c):
			default:
				log.Debug("invalid Forwarded header: unexpected character %q in key", c)
				return nil
			}
		case stateTokenValue:
			switch {
			case c == ';', c == ',':
				if valStart >= 0 && isForKey {
					result = append(result, extractForValue(value[valStart:i]))
				}
				valStart = -1
				isForKey = false
				state = stateKey
			case isOWS(c):
				if valStart >= 0 {
					if isForKey {
						result = append(result, extractForValue(value[valStart:i]))
					}
					valStart = -1
					isForKey = false
				}
			case internal.IsHTTPTokenChar(c):
				if valStart < 0 {
					log.Debug("invalid Forwarded header: unexpected character %q after value", c)
					return nil
				}
			default:
				log.Debug("invalid Forwarded header: unexpected character %q in token value", c)
				return nil
			}
		case stateQuotedValue:
			switch {
			case c == '\\':
				if !hasEscape {
					hasEscape = true
					escapeBuf.Reset()
					escapeBuf.WriteString(value[valStart:i])
				}
				state = stateQuotedEscape
			case c == '"':
				if isForKey {
					var val string
					if hasEscape {
						val = escapeBuf.String()
					} else {
						val = value[valStart:i]
					}
					result = append(result, extractForValue(val))
				}
				valStart = -1
				isForKey = false
				hasEscape = false
				state = stateTokenValue
			default:
				if hasEscape {
					escapeBuf.WriteByte(c)
				}
			}
		case stateQuotedEscape:
			// RFC 7230: quoted-pair = "\" ( HTAB / SP / VCHAR / obs-text )
			escapeBuf.WriteByte(c)
			state = stateQuotedValue
		}
	}
	switch state {
	case stateKey:
		if keyStart >= 0 {
			log.Debug("invalid Forwarded header: unexpected end of input while reading key")
			return nil
		}
	case stateTokenValue:
		if valStart >= 0 && isForKey {
			result = append(result, extractForValue(value[valStart:]))
		}
	case stateQuotedValue, stateQuotedEscape:
		log.Debug("invalid Forwarded header: unexpected end of input in quoted value")
		return nil
	}
	return result
}

// isOWS returns true if c is optional whitespace (SP or HTAB) per RFC 7230.
func isOWS(c byte) bool {
	return c == ' ' || c == '\t'
}

func extractForValue(s string) string {
	if len(s) == 0 {
		return s
	}
	if s[0] == '[' {
		for i := 1; i < len(s); i++ {
			if s[i] == ']' {
				return s[1:i]
			}
		}
		return s
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return s
	}
	i := strings.IndexRune(s, ':')
	if i == -1 {
		return s
	}
	return s[:i]
}

func parseIP(s string) netip.Addr {
	if ip, err := netip.ParseAddr(s); err == nil {
		return ip
	}
	if h, _, err := net.SplitHostPort(s); err == nil {
		if ip, err := netip.ParseAddr(h); err == nil {
			return ip
		}
	}
	return netip.Addr{}
}

var (
	ipv6SpecialNetworks = [...]netip.Prefix{
		netip.MustParsePrefix("fec0::/10"), // site local
	}

	// This IP block is not routable on internet and an industry standard/trend
	// is emerging to use it for traditional IT-managed networking environments
	// with limited RFC1918 space allocations. This is also frequently used by
	// kubernetes pods' internal networking. It is hence deemed private for the
	// purpose of Client IP extraction.
	k8sInternalIPv4Prefix = netip.MustParsePrefix("100.65.0.0/10")
)

func isGlobalIP(ip netip.Addr) bool {
	// See https://www.rfc-editor.org/rfc/rfc4193.txt for more details.
	isGlobal := ip.IsValid() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !k8sInternalIPv4Prefix.Contains(ip)
	if !isGlobal || !ip.Is6() {
		return isGlobal
	}
	for _, n := range ipv6SpecialNetworks {
		if n.Contains(ip) {
			return false
		}
	}
	return isGlobal
}
