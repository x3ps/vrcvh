package credentials

import (
	"bytes"
	"errors"
	"io"
	"os"
)

var errProxySecret = errors.New("proxy secret file missing, insecure or invalid")

// ReadProxySecret reads a private user:password file with an optional LF or CRLF.
func ReadProxySecret(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errProxySecret
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errProxySecret
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !private(f) {
		return "", errProxySecret
	}
	const maxSecret = 4096
	data, err := io.ReadAll(io.LimitReader(f, maxSecret+3))
	defer clear(data)
	if err != nil {
		return "", errProxySecret
	}
	if line, ok := bytes.CutSuffix(data, []byte("\n")); ok {
		data = bytes.TrimSuffix(line, []byte("\r"))
	}
	if len(data) > maxSecret || bytes.IndexByte(data, ':') <= 0 || bytes.ContainsAny(data, "\r\n\x00") {
		return "", errProxySecret
	}
	return string(data), nil
}
