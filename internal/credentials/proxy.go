package credentials

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
)

var (
	errProxySecret = errors.New("proxy secret file missing, insecure or invalid")
	errTokenFile   = errors.New("token file missing, insecure or invalid")
	errPrivateLine = errors.New("invalid private line")
)

// ReadProxySecret reads a private user:password file with an optional LF or CRLF.
func ReadProxySecret(path string) (string, error) {
	line, err := readPrivateLine(path, 4096)
	if err != nil || strings.IndexByte(line, ':') <= 0 {
		return "", errProxySecret
	}
	return line, nil
}

// ReadTokenEnv reads one literal assignment, not a shell or dotenv file.
// The caller validates the bearer just as it would an environment value.
func ReadTokenEnv(path string) (string, error) {
	const prefix = "VRCVH_TOKEN="
	line, err := readPrivateLine(path, len(prefix)+512)
	token, ok := strings.CutPrefix(line, prefix)
	if err != nil || !ok || token == "" || strings.ContainsAny(token, " \t\v\f#'\"\ufeff") ||
		strings.Contains(strings.TrimRight(token, "="), "=") {
		return "", errTokenFile
	}
	return token, nil
}

func readPrivateLine(path string, limit int) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errPrivateLine
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errPrivateLine
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !private(f) {
		return "", errPrivateLine
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+3))
	defer clear(data)
	if err != nil {
		return "", errPrivateLine
	}
	if line, ok := bytes.CutSuffix(data, []byte("\n")); ok {
		data = bytes.TrimSuffix(line, []byte("\r"))
	}
	if len(data) > limit || bytes.ContainsAny(data, "\r\n\x00") {
		return "", errPrivateLine
	}
	return string(data), nil
}
