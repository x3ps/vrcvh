package media

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"vrcvh/internal/api"
)

// A manifest Handler serves only rewritten resources of this representation.
// A file Handler serves one file, including its seekable byte ranges.
type Input struct {
	Handler http.Handler
	Name    string
}

type Options struct {
	Video                          Input
	Audio                          *Input
	Dir                            string
	Duration                       float64
	TranscodeAudio, TranscodeVideo bool
	Height                         int
	Adaptive, RequireAudio         bool
	Bitrate                        int64
	Reserve                        func(int64) error
	Release                        func(int64)
}

type adapter struct {
	srv    *http.Server
	base   string
	urls   []string
	cancel context.CancelFunc
}

var resource = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,191}$`)

// Always use the adapter itself as FFmpeg's explicit HTTP proxy. Even an
// absolute URI in a nested playlist can reach only this server; it neither
// resolves names nor forwards arbitrary requests. Each input has its own key.
func connect(ctx context.Context, o Options) (*adapter, error) {
	inputs := []Input{o.Video}
	if o.Audio != nil {
		inputs = append(inputs, *o.Audio)
	}
	routes := make(map[string]Input, len(inputs))
	for i := range inputs {
		if inputs[i].Name == "" {
			inputs[i].Name = "media.mp4"
		}
		if inputs[i].Handler == nil || !resource.MatchString(inputs[i].Name) {
			return nil, unsupported()
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	host := listener.Addr().String()
	a := &adapter{base: "http://" + host, cancel: cancel}
	for _, in := range inputs {
		key := api.ID()
		routes[key] = in
		a.urls = append(a.urls, a.base+"/"+key+"/"+in.Name)
	}
	a.srv = &http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0), BaseContext: func(net.Listener) context.Context { return ctx }, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		in, ok := routes[key]
		if r.Host != host || !ok || r.URL.RawQuery != "" || r.URL.RawPath != "" || !resource.MatchString(name) || (name != in.Name && !strings.HasSuffix(in.Name, ".m3u8")) || (r.Method != "GET" && r.Method != "HEAD") {
			http.NotFound(w, r)
			return
		}
		r.URL.Scheme = ""
		r.URL.Host = ""
		r.URL.Path = "/" + name
		r.RequestURI = r.URL.Path
		in.Handler.ServeHTTP(w, r)
	})}
	go a.srv.Serve(listener)
	context.AfterFunc(ctx, func() { a.srv.Close() })
	return a, nil
}
func (a *adapter) close() { a.cancel(); a.srv.Close() }

func (a *adapter) appendInputs(args []string, seek float64, threads string) []string {
	for _, url := range a.urls {
		formats := containers + audioContainers
		if strings.HasSuffix(url, ".m3u8") {
			formats += ",hls"
			args = append(args, "-f", "hls")
		}
		if seek > 0 {
			args = append(args, "-ss", decimal(seek))
		}
		args = append(args, "-protocol_whitelist", "http,tcp", "-http_proxy", a.base, "-format_whitelist", formats, "-threads", threads, "-i", url)
	}
	return args
}
