package config

import "testing"

// public_base_url is the address clients paste into their configuration: it
// must be an http(s) address with a host, and a trailing slash is dropped so
// the /v1 suffixes stay clean. An empty value is allowed and means "use the
// address the browser used".
func TestParsePublicBaseURL(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
		bad  bool
	}{
		{name: "empty", raw: "", want: ""},
		{name: "https", raw: "https://quick.example.com", want: "https://quick.example.com"},
		{name: "trailing slash", raw: "https://quick.example.com/", want: "https://quick.example.com"},
		{name: "port", raw: "http://127.0.0.1:18082", want: "http://127.0.0.1:18082"},
		{name: "no scheme", raw: "quick.example.com", bad: true},
		{name: "wrong scheme", raw: "ftp://quick.example.com", bad: true},
		{name: "query", raw: "https://quick.example.com/?a=1", bad: true},
		{name: "fragment", raw: "https://quick.example.com/#x", bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizePublicBaseURL(tc.raw)
			if tc.bad {
				if err == nil {
					t.Fatalf("NormalizePublicBaseURL(%q) = %q, want an error", tc.raw, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("NormalizePublicBaseURL(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
		})
	}

	cfg, err := Parse([]byte("public_base_url: https://quick.example.com/\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicBaseURL != "https://quick.example.com" {
		t.Fatalf("parsed public_base_url = %q", cfg.PublicBaseURL)
	}
	if _, err := Parse([]byte("public_base_url: quick.example.com\n"), "test"); err == nil {
		t.Fatal("a host without a scheme was accepted")
	}
}
