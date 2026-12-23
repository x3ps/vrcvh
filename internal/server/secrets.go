package server

import (
	"vrcvh/internal/credentials"
	"vrcvh/internal/egress"
)

// Keep credentials separate from the profiles copied into outbound routes.
func proxySecrets(profiles map[string]egress.Profile) (map[string]string, error) {
	var secrets map[string]string
	for name, profile := range profiles {
		if profile.SecretFile == "" {
			continue
		}
		secret, err := credentials.ReadProxySecret(profile.SecretFile)
		if err != nil {
			return nil, err
		}
		if secrets == nil {
			secrets = make(map[string]string)
		}
		secrets[name] = secret
	}
	return secrets, nil
}
