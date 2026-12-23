package settings

import (
	"encoding/json"
	"errors"
	"strconv"
)

var errUnknown = errors.New("unknown application setting")

func documentValue(k string, x any) (parsed, error) {
	d, ok := schema[k]
	if !ok {
		return parsed{}, errUnknown
	}
	switch d.kind {
	case "boolean":
		if v, ok := x.(bool); ok {
			return parse(k, strconv.FormatBool(v))
		}
	case "integer":
		if v, ok := x.(int64); ok {
			return parse(k, strconv.FormatInt(v, 10))
		}
	case "object":
		if table, ok := x.(map[string]any); ok {
			for name, item := range table {
				switch k {
				case "bandwidth.sources", "bandwidth.proxies":
					rate, ok := item.(string)
					if _, err := ParseRate(rate); !ok || err != nil || !identifier.MatchString(name) {
						return parsed{}, errors.New("invalid rate or name for " + k)
					}
				case "quality.profiles", "proxies":
					if _, ok := item.(map[string]any); !ok || k == "quality.profiles" && !identifier.MatchString(name) {
						return parsed{}, errors.New("invalid profile for " + k)
					}
				}
			}
			return structured(k, table)
		}
	case "array":
		switch list := x.(type) {
		case []map[string]any:
			return structured(k, list)
		case []any:
			for _, item := range list {
				if _, ok := item.(map[string]any); !ok {
					return parsed{}, errors.New("expected rule table")
				}
			}
			return structured(k, list)
		}
	default:
		if v, ok := x.(string); ok {
			return parse(k, v)
		}
	}
	return parsed{}, errors.New("invalid TOML type for " + k)
}

func structured(k string, x any) (parsed, error) {
	b, err := json.Marshal(x)
	if err != nil {
		return parsed{}, errors.New("invalid table for " + k)
	}
	return parsed{text: string(b)}, nil
}
