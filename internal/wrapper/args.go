package wrapper

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"vrcvh/internal/api"
)

func parseArgs(args []string, respectPlayerHeight bool) (api.ResolveRequest, bool) {
	in := api.ResolveRequest{Player: "avpro"}
	var getURL, end bool
	var format, allow string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !end && strings.HasPrefix(arg, "-") {
			flag, value, inline := strings.Cut(arg, "=")
			switch flag {
			case "-f", "--format", "--exp-allow":
				if !inline {
					i++
					if i == len(args) {
						return in, false
					}
					value = args[i]
				}
				if value == "" || strings.HasPrefix(value, "-") || strings.Contains(value, "://") {
					return in, false
				}
				if flag == "--exp-allow" {
					if allow != "" {
						return in, false
					}
					allow = value
				} else {
					if format != "" {
						return in, false
					}
					format = value
				}
				continue
			case "-g", "--get-url":
				getURL = true
			case "--no-check-certificate", "--no-cache-dir", "--rm-cache-dir":
				// Compatibility flags only. Never disable TLS verification.
			case "--":
				end = true
			default:
				return in, false
			}
			if inline {
				return in, false
			}
			continue
		}
		if in.URL != "" || arg == "" {
			return in, false
		}
		in.URL = arg
	}
	if strings.Contains(format, "[protocol^=http]") {
		in.Player = "unity"
	}
	if respectPlayerHeight {
		in.MaxHeight = playerHeight(format)
	}
	return in, getURL && allowedURL(in.URL, allow)
}

// Read only complete numeric upper bounds, never evaluate the format selector.
func playerHeight(format string) int {
	var limit int
	for {
		_, rest, ok := strings.Cut(format, "[")
		if !ok {
			return limit
		}
		filter, tail, ok := strings.Cut(rest, "]")
		if !ok {
			return limit
		}
		format = tail
		value, ok := strings.CutPrefix(filter, "height<")
		if !ok {
			continue
		}
		value, inclusive := strings.CutPrefix(value, "=")
		n, err := strconv.ParseUint(strings.TrimPrefix(value, "?"), 10, strconv.IntSize-1)
		if err != nil {
			continue
		}
		height := int(n)
		if !inclusive {
			height--
		}
		if height > 0 && (limit == 0 || height < limit) {
			limit = height
		}
	}
}

func allowedURL(raw, allow string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.HasSuffix(u.Host, ":") || strings.Contains(raw, `\`) || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if err == nil {
		if ip.Zone() != "" || ip.Is6() != strings.HasPrefix(u.Host, "[") {
			return false
		}
	} else {
		host, err = idna.Lookup.ToASCII(host)
		host = strings.TrimSuffix(host, ".")
		if err != nil || host == "" || strings.ContainsAny(u.Host, "[]") || strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
			return false
		}
	}
	if allow == "" {
		return true
	}
	for domain := range strings.SplitSeq(allow, ",") {
		domain = strings.TrimSpace(domain)
		if ip.IsValid() {
			if other, err := netip.ParseAddr(domain); err == nil && other == ip {
				return true
			}
			continue
		}
		d, err := idna.Lookup.ToASCII(domain)
		d = strings.TrimSuffix(d, ".")
		if err == nil && d != "" && (host == d || strings.HasSuffix(host, "."+d)) {
			return true
		}
	}
	return false
}
