package settings

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Values contains the validated settings for the lifetime of a server.
type Values struct {
	values map[string]parsed
}

// New accepts application tables decoded from TOML. It retains no caller maps.
func New(root map[string]any) (*Values, error) {
	values := make(map[string]parsed, len(schema))
	for group, x := range root {
		if group == "rules" || group == "proxies" {
			p, err := documentValue(group, x)
			if err != nil {
				return nil, err
			}
			values[group] = p
			continue
		}
		section, ok := x.(map[string]any)
		if !ok || strings.Contains(group, ".") {
			return nil, errUnknown
		}
		if len(section) == 0 {
			known := false
			for k := range schema {
				if strings.HasPrefix(k, group+".") {
					known = true
					break
				}
			}
			if !known {
				return nil, errUnknown
			}
		}
		for name, item := range section {
			k := group + "." + name
			p, err := documentValue(k, item)
			if err != nil {
				return nil, err
			}
			values[k] = p
		}
	}
	for k, d := range schema {
		if _, ok := values[k]; ok {
			continue
		}
		p, err := parse(k, d.initial)
		if err != nil {
			return nil, err
		}
		values[k] = p
	}
	name := values["quality.default"].text
	quality, _ := root["quality"].(map[string]any)
	if profiles, ok := quality["profiles"].(map[string]any); ok {
		if _, exists := profiles[name]; !exists {
			return nil, errors.New("unknown default quality profile")
		}
	} else if name != schema["quality.default"].initial {
		var defaults map[string]json.RawMessage
		if json.Unmarshal([]byte(defaultProfiles), &defaults) != nil || defaults[name] == nil {
			return nil, errors.New("unknown default quality profile")
		}
	}
	return &Values{values: values}, nil
}

func (v *Values) Get(k string) string             { return v.values[k].text }
func (v *Values) Bool(k string) bool              { return v.Get(k) == "true" }
func (v *Values) Int(k string) int64              { return v.values[k].n }
func (v *Values) Duration(k string) time.Duration { return time.Duration(v.Int(k)) }
