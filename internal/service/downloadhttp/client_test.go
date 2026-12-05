package downloadhttp

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestValidateDownloadDestinations(t *testing.T) {
	hosts := []string{"*.music.example", "covers.example", "127.0.0.1"}
	for rawURL, allowed := range map[string]bool{
		"https://CDN.music.example./song": true,
		"http://covers.example/cover":     true,
		"https://music.example":           false,
		"https://extra.covers.example":    false,
		"https://evil-music.example":      false,
		"ftp://covers.example":            false,
		"https://user@covers.example":     false,
		"http://127.0.0.1":                false,
	} {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := ValidateURL(u, hosts); (got == nil) != allowed {
			t.Errorf("ValidateURL(%q) = %v", rawURL, got)
		}
	}
	for address, allowed := range map[string]bool{
		"198.18.0.1": false, "169.254.0.1": false, "10.0.0.1": false,
		"100.64.0.1": false, "fc00::1": false, "::1": false, "::ffff:192.168.1.1": false,
		"64:ff9b::1": false, "2002::1": false, "1.1.1.1": true, "2606:4700:4700::1111": true,
	} {
		if got := publicIP(netip.MustParseAddr(address)); got != allowed {
			t.Errorf("publicIP(%q) = %t", address, got)
		}
	}
	// The transport must also inspect the resolved peer when the host itself is permitted.
	client := NewClient([]string{"localhost"})
	_, err := client.Get("http://localhost:0")
	if err == nil || !strings.Contains(err.Error(), "not publicly routable") {
		t.Fatalf("expected rejection at connect time, got %v", err)
	}
}

func TestDownloadCoverChecksBodyInsteadOfTrustingHeaders(t *testing.T) {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, contentType string
		data              []byte
		valid             bool
	}{
		{"HTML error with image header", "image/jpeg", []byte("<!doctype html><title>CDN unavailable</title>"), false},
		{"real image with generic header", "application/octet-stream", picture.Bytes(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{Request: req, StatusCode: http.StatusOK,
					Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(bytes.NewReader(tc.data))}, nil
			})}
			got, err := DownloadCover(context.Background(), client, "https://covers.example/cover", "")
			if tc.valid {
				if err != nil || !bytes.Equal(got, tc.data) {
					t.Fatalf("expected original image, got %d bytes, err=%v", len(got), err)
				}
			} else if !errors.Is(err, ErrInvalidCover) || got != nil {
				t.Fatalf("invalid optional artwork was handed to the tagger: %d bytes, err=%v", len(got), err)
			}
		})
	}
}

func TestDownloadRechecksRedirectHost(t *testing.T) {
	calls := 0
	policy := &transport{hosts: []string{"covers.example"}, next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://other.example/"}},
			Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})}
	_, err := DownloadCover(context.Background(), &http.Client{Transport: policy}, "https://covers.example/cover", "")
	if err == nil || !strings.Contains(err.Error(), "not allowed") || calls != 1 {
		t.Fatalf("unexpected redirect result, calls=%d, err=%v", calls, err)
	}
}
