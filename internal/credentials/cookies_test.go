package credentials

import (
	"net/url"
	"strings"
	"testing"
)

func TestCookieScope(t *testing.T) {
	const input = header + "\n#HttpOnly_.youtube.com\tTRUE\t/watch\tTRUE\t0\tSID\tprivate\nwww.youtube.com\tFALSE\t/\tFALSE\t0\thost\tlocal\n.other.org\tTRUE\t/\tTRUE\t0\tforeign\tsecret\n"
	filtered, domains, err := Filter("youtube", []byte(input))
	if err != nil || len(domains) != 2 || strings.Contains(string(filtered), "foreign") {
		t.Fatal("wrong client filtering", err)
	}
	sel := Selection{Service: "youtube", Cookies: filtered}
	jar, err := sel.Jar()
	if err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]int{"https://www.youtube.com/watch": 2, "https://m.youtube.com/watch/sub": 1, "http://www.youtube.com/watch": 1, "https://www.youtube.com/watching": 1, "https://youtu.be/watch": 0, "https://notyoutube.com/watch": 0, "https://other.org/watch": 0} {
		u, _ := url.Parse(addr)
		if got := len(jar.Cookies(u)); got != want {
			t.Errorf("%s: %d cookies, want %d", addr, got, want)
		}
	}
	for _, row := range []string{".com\tTRUE\t/\tTRUE\t0\tname\tval", ".youtube.com\tFALSE\t/\tTRUE\t0\tname\tval", ".youtube.com\tTRUE\t/\tTRUE\t1\tname\tval", ".youtube.com\tTRUE\t/\tTRUE\t0\t__Host-test\tval"} {
		if _, _, err := Filter("youtube", []byte(header+"\n"+row)); err == nil {
			t.Error("invalid cookie accepted")
		}
	}
}
