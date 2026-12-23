package credentials

import (
	"strconv"
	"strings"

	"vrcvh/internal/api"
)

type Selection struct {
	Scope, Profile, Service string
	Generation              int64
	Browser                 string `json:"-"`
	Cookies                 []byte `json:"-"`
}

var errRequired = api.Err(403, "credentials_required", "Selected credentials are expired or unavailable")

func (s *Service) Select(host, serverProfile string) (Selection, error) {
	if serverProfile != "" && serverProfile != "none" {
		profile, ok := s.profiles[serverProfile]
		if !ok {
			return Selection{}, errRequired
		}
		if profile.Kind != "none" {
			target := canonical(profile.Service)
			if target == "" {
				return Selection{}, errRequired
			}
			if target == ServiceForHost(host) {
				return s.serverSelection(Selection{Service: target}, serverProfile, profile)
			}
		}
	}
	return Selection{Scope: "public"}, nil
}

func (s *Service) Valid(scope string) bool {
	if scope == "public" || scope == "private" {
		return true
	}
	rest, ok := strings.CutPrefix(scope, "server:")
	if !ok {
		return false
	}
	id, version, ok := strings.Cut(rest, ":")
	if !ok || id == "" || version == "" || version[0] < '1' || version[0] > '9' {
		return false
	}
	gen, err := strconv.ParseInt(version, 10, 64)
	return err == nil && s.validServer(id, gen)
}
