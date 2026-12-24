package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"vrcvh/internal/api"
	"vrcvh/internal/bandwidth"
	"vrcvh/internal/quality"
	"vrcvh/internal/resolver"
	"vrcvh/internal/settings"
)

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func probeFixture(t *testing.T, permits int64, transport probeTransport) (*upstream, quality.Choice) {
	t.Helper()
	values, err := settings.New(map[string]any{"download": map[string]any{"connections_per_video": permits}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{bandwidth: bandwidth.New(values)}
	t.Cleanup(s.bandwidth.Close)
	up := &upstream{Source: resolver.Source{Extractor: "hosted"}}
	up.Client = &http.Client{Transport: segmentTransport{s: s, flow: up.flow(), base: transport}}
	return up, quality.Choice{
		Video:   resolver.Format{URL: "https://media.example.org/video", AudioCodec: "none"},
		Audio:   &resolver.Format{URL: "https://media.example.org/audio", VideoCodec: "none"},
		Virtual: true,
	}
}

func TestProbePairTiming(t *testing.T) {
	for _, tc := range []struct {
		name    string
		permits int64
		elapsed time.Duration
	}{
		{"parallel", 2, 80 * time.Millisecond},
		{"serialized", 1, 140 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				up, choice := probeFixture(t, tc.permits, func(r *http.Request) (*http.Response, error) {
					delay := 80 * time.Millisecond
					if r.URL.Path == "/audio" {
						delay = 60 * time.Millisecond
					}
					time.Sleep(delay)
					return &http.Response{
						StatusCode: http.StatusPartialContent, ContentLength: 6,
						Header: http.Header{"Content-Range": {"bytes 0-5/100"}},
						Body:   io.NopCloser(strings.NewReader(r.URL.Path)),
					}, nil
				})
				start := time.Now()
				if err := up.probePair(t.Context(), &choice); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != tc.elapsed {
					t.Fatalf("%d permits: took %s, want %s", tc.permits, elapsed, tc.elapsed)
				}
				if string(choice.Video.Prefix) != "/video" || string(choice.Audio.Prefix) != "/audio" || choice.Video.Size != 100 || choice.Audio.Size != 100 {
					t.Fatal("probe results lost or assigned to the wrong track")
				}
			})
		})
	}
}

func TestProbePairCancellation(t *testing.T) {
	for _, failure := range []string{"video", "audio", "viewer"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := make(chan struct{}, 2)
				gate := make(chan struct{})
				stopped := make(chan struct{}, 2)
				up, choice := probeFixture(t, 2, func(r *http.Request) (*http.Response, error) {
					started <- struct{}{}
					if r.URL.Path == "/"+failure {
						<-gate
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					}
					<-r.Context().Done()
					time.Sleep(time.Millisecond) // A route cannot close before this request exits.
					stopped <- struct{}{}
					return nil, r.Context().Err()
				})
				result := make(chan error, 1)
				go func() { result <- up.probePair(ctx, &choice) }()
				<-started
				<-started
				if failure == "viewer" {
					cancel()
				} else {
					close(gate)
				}
				err := <-result
				if failure == "viewer" {
					if !errors.Is(err, context.Canceled) || canFallback(err) || failedAudio(err) || len(stopped) != 2 {
						t.Fatalf("viewer cancellation: %v, stopped %d", err, len(stopped))
					}
					return
				}
				var status *api.Error
				if !errors.As(err, &status) || status.Code != "range_unavailable" || failedAudio(err) != (failure == "audio") || len(stopped) != 1 {
					t.Fatalf("%s failure: %v, stopped %d", failure, err, len(stopped))
				}
			})
		})
	}
}
