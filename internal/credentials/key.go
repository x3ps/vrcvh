// Package credentials isolates service cookies and seals persistent secrets.
package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"vrcvh/internal/config"
)

type Service struct {
	db             *sql.DB
	aead           cipher.AEAD
	fingerprintKey []byte
	profiles       map[string]config.Profile
	mu             sync.Mutex
}

var errKey = errors.New("master key missing, insecure, invalid or does not match this database")
var errSecret = errors.New("cannot authenticate encrypted data")

func New(db *sql.DB, c config.Config) (*Service, error) {
	var verifier []byte
	err := db.QueryRow(`SELECT verifier FROM credential_key WHERE id=1`).Scan(&verifier)
	fresh := errors.Is(err, sql.ErrNoRows)
	if fresh {
		var stored bool
		if db.QueryRow(`SELECT EXISTS(SELECT 1 FROM server_cookie_profiles)
			OR EXISTS(SELECT 1 FROM videos) OR EXISTS(SELECT 1 FROM jobs)`).Scan(&stored) != nil || stored {
			return nil, errKey
		}
	} else if err != nil {
		return nil, errKey
	}
	key, err := masterKey(c.Storage.KeyFile, fresh)
	if err != nil {
		return nil, errKey
	}
	defer clear(key)
	check, err := hkdf.Key(sha256.New, key, nil, "vrcvh/master/check/v1", 32)
	if err != nil {
		return nil, errKey
	}
	if fresh {
		if _, err = db.Exec(`INSERT INTO credential_key(id,verifier,messages) VALUES(1,?,0)`, check); err != nil {
			return nil, errKey
		}
	} else if !hmac.Equal(verifier, check) {
		return nil, errKey
	}
	fingerprintKey, err := hkdf.Key(sha256.New, key, nil, "vrcvh/profile/fingerprint/v1", 32)
	if err != nil {
		return nil, errKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errKey
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, errKey
	}
	s := &Service{db: db, aead: aead, fingerprintKey: fingerprintKey, profiles: c.Profiles}
	if err := s.reconcileProfiles(); err != nil {
		return nil, err
	}
	return s, nil
}

// CreatePrivate exclusively creates an owner-only file, validating access
// before the caller writes any secret.
func CreatePrivate(path string) (*os.File, error) {
	f, err := createPrivate(path)
	if err != nil {
		return nil, err
	}
	if !private(f) {
		f.Close()
		os.Remove(path)
		return nil, os.ErrPermission
	}
	return f, nil
}

func masterKey(path string, create bool) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) && create {
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, errKey
		}
		f, err = CreatePrivate(path)
		if err != nil {
			return nil, errKey
		}
		key := make([]byte, 32)
		rand.Read(key)
		_, err = f.Write(key)
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return nil, errKey
		}
		return key, nil
	}
	if err != nil {
		return nil, errKey
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != 32 || !private(f) {
		return nil, errKey
	}
	key := make([]byte, 32)
	if _, err = io.ReadFull(f, key); err != nil {
		return nil, errKey
	}
	return key, nil
}

// Reserve before encrypting, independently of the caller's eventual write. A
// crash or rejected update may waste a nonce budget slot but cannot reuse one.
func (s *Service) Seal(plain []byte, aad string) ([]byte, error) {
	result, err := s.db.Exec(`UPDATE credential_key SET messages=messages+1 WHERE id=1 AND messages<4294967295`)
	if err != nil {
		return nil, errors.New("cannot reserve encryption counter")
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, errors.New("master key encryption budget exhausted")
	}
	return s.aead.Seal(nil, nil, plain, []byte(aad)), nil
}

func (s *Service) Open(ciphertext []byte, aad string) ([]byte, error) {
	plain, err := s.aead.Open(nil, nil, ciphertext, []byte(aad))
	if err != nil {
		return nil, errSecret
	}
	return plain, nil
}
