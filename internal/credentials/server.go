package credentials

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"

	"vrcvh/internal/api"
	"vrcvh/internal/config"
)

// Only the trusted local configuration can supply paths or browser names.
// A file snapshot binds the generation to the actual bytes, not its mtime.
func (s *Service) serverSource(profile config.Profile) (data, fingerprint []byte, err error) {
	mac := hmac.New(sha256.New, s.fingerprintKey)
	fmt.Fprintf(mac, "%s\x00%s\x00%s\x00", profile.Kind, profile.Service, profile.Source)
	switch profile.Kind {
	case "file":
		info, err := os.Stat(profile.Source)
		if err != nil || !info.Mode().IsRegular() {
			return nil, nil, errRequired
		}
		file, err := os.Open(profile.Source)
		if err != nil {
			return nil, nil, errRequired
		}
		defer file.Close()
		info, err = file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > MaxSize {
			return nil, nil, errRequired
		}
		data, err = io.ReadAll(io.LimitReader(file, MaxSize+1))
		if err != nil || len(data) > MaxSize {
			return nil, nil, errRequired
		}
		mac.Write(data)
	case "browser":
		if profile.Source == "" {
			return nil, nil, errRequired
		}
	default:
		return nil, nil, errRequired
	}
	return data, mac.Sum(nil), nil
}

// Reconcile before the library decides which generations to keep. A temporary
// read failure leaves the generation intact but Valid denies access to it.
func (s *Service) reconcileProfiles() error {
	rows, err := s.db.Query(`SELECT name,fingerprint FROM server_cookie_profiles`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type savedProfile struct {
		name        string
		fingerprint []byte
	}
	var saved []savedProfile
	for rows.Next() {
		var p savedProfile
		if err := rows.Scan(&p.name, &p.fingerprint); err != nil {
			return err
		}
		saved = append(saved, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Exhausting rows releases the store's single connection before writes.
	for _, p := range saved {
		profile, ok := s.profiles[p.name]
		if !ok || profile.Kind == "none" {
			if _, err := s.db.Exec(`DELETE FROM server_cookie_profiles WHERE name=?`, p.name); err != nil {
				return err
			}
			continue
		}
		data, fingerprint, err := s.serverSource(profile)
		clear(data)
		if err == nil && !hmac.Equal(fingerprint, p.fingerprint) {
			if err := s.advanceProfile(p.name, fingerprint); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) advanceProfile(name string, fingerprint []byte) error {
	_, err := s.db.Exec(`UPDATE server_cookie_profiles SET generation=generation+1,fingerprint=? WHERE name=?`, fingerprint, name)
	return err
}

func (s *Service) serverSelection(p Selection, name string, profile config.Profile) (Selection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, fingerprint, err := s.serverSource(profile)
	if err != nil {
		return Selection{}, err
	}
	if profile.Kind == "file" {
		defer clear(raw)
		p.Cookies, _, err = parse(p.Service, raw, false, nil)
		if err != nil {
			return Selection{}, errRequired
		}
	} else {
		p.Browser = profile.Source
	}
	var prev []byte
	err = s.db.QueryRow(`SELECT id,generation,fingerprint FROM server_cookie_profiles WHERE name=?`, name).Scan(&p.Profile, &p.Generation, &prev)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		p.Profile = api.ID()
		p.Generation = 1
		_, err = s.db.Exec(`INSERT INTO server_cookie_profiles(name,id,fingerprint,generation) VALUES(?,?,?,1)`, name, p.Profile, fingerprint)
	case err != nil:
		return Selection{}, errRequired
	case !hmac.Equal(fingerprint, prev):
		p.Generation++
		err = s.advanceProfile(name, fingerprint)
	}
	if err != nil {
		return Selection{}, errRequired
	}
	p.Scope = fmt.Sprintf("server:%s:%d", p.Profile, p.Generation)
	return p, nil
}

func (s *Service) validServer(id string, generation int64) bool {
	var name string
	var previous []byte
	if err := s.db.QueryRow(`SELECT name,fingerprint FROM server_cookie_profiles WHERE id=? AND generation=?`, id, generation).Scan(&name, &previous); err != nil {
		return false
	}
	profile, ok := s.profiles[name]
	if !ok {
		return false
	}
	data, current, err := s.serverSource(profile)
	clear(data)
	return err == nil && hmac.Equal(previous, current)
}
