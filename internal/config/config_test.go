package config

import (
	"strings"
	"testing"
)

func oidcEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range []string{
		"WISHBONE_OIDC_ISSUER", "WISHBONE_OIDC_CLIENT_ID", "WISHBONE_OIDC_CLIENT_SECRET",
		"WISHBONE_OIDC_REDIRECT_URL", "WISHBONE_OIDC_NAME", "WISHBONE_BASE_URL",
		"WISHBONE_SECURE_COOKIES", "WISHBONE_SECRET_KEY",
	} {
		t.Setenv(k, kv[k])
	}
}

func TestBarcodeIsOffByDefaultAndIndependent(t *testing.T) {
	oidcEnv(t, nil)
	t.Setenv("WISHBONE_FETCH_ENABLED", "false")
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		t.Setenv("WISHBONE_BARCODE_ENABLED", value)
		c, err := Load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.BarcodeEnabled != want || c.FetchEnabled {
			t.Errorf("%q: barcode %v, fetch %v", value, c.BarcodeEnabled, c.FetchEnabled)
		}
	}
}

func TestOIDCOffByDefault(t *testing.T) {
	oidcEnv(t, nil)
	c, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.OIDCEnabled() {
		t.Error("OIDC enabled with no issuer")
	}
}

func TestOIDCConfigured(t *testing.T) {
	oidcEnv(t, map[string]string{
		"WISHBONE_OIDC_ISSUER":        "https://auth.example.com",
		"WISHBONE_OIDC_CLIENT_ID":     "wishbone",
		"WISHBONE_OIDC_CLIENT_SECRET": "s3cret",
		"WISHBONE_BASE_URL":           "https://wishes.example.com/",
	})
	c, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got, want := c.OIDCRedirectURL, "https://wishes.example.com/auth/oidc/callback"; got != want {
		t.Errorf("redirect = %q, want %q", got, want)
	}
	if c.OIDCName != "single sign-on" {
		t.Errorf("name = %q", c.OIDCName)
	}
}

func TestOIDCRefusesIncompleteConfig(t *testing.T) {
	full := map[string]string{
		"WISHBONE_OIDC_ISSUER":        "https://auth.example.com",
		"WISHBONE_OIDC_CLIENT_ID":     "wishbone",
		"WISHBONE_OIDC_CLIENT_SECRET": "s3cret",
		"WISHBONE_BASE_URL":           "https://wishes.example.com",
	}
	cases := []struct {
		name    string
		drop    string
		set     map[string]string
		wantErr string
	}{
		{name: "no client id", drop: "WISHBONE_OIDC_CLIENT_ID", wantErr: "WISHBONE_OIDC_CLIENT_ID"},
		{name: "no client secret", drop: "WISHBONE_OIDC_CLIENT_SECRET", wantErr: "WISHBONE_OIDC_CLIENT_SECRET"},
		{name: "no redirect or base url", drop: "WISHBONE_BASE_URL", wantErr: "WISHBONE_OIDC_REDIRECT_URL"},
		{name: "http issuer with secure cookies",
			set: map[string]string{"WISHBONE_OIDC_ISSUER": "http://auth.example.com"}, wantErr: "https"},
		{name: "relative issuer",
			set: map[string]string{"WISHBONE_OIDC_ISSUER": "auth.example.com"}, wantErr: "https"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kv := map[string]string{}
			for k, v := range full {
				if k != tc.drop {
					kv[k] = v
				}
			}
			for k, v := range tc.set {
				kv[k] = v
			}
			oidcEnv(t, kv)
			_, err := Load()
			if err == nil {
				t.Fatal("Load accepted an incomplete OIDC config")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want mention of %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Error("error message contains the client secret")
			}
		})
	}
}

func TestOIDCAllowsHTTPForLocalDevelopment(t *testing.T) {
	oidcEnv(t, map[string]string{
		"WISHBONE_OIDC_ISSUER":        "http://localhost:9091",
		"WISHBONE_OIDC_CLIENT_ID":     "wishbone",
		"WISHBONE_OIDC_CLIENT_SECRET": "s3cret",
		"WISHBONE_OIDC_REDIRECT_URL":  "http://localhost:8080/auth/oidc/callback",
		"WISHBONE_SECURE_COOKIES":     "false",
	})
	if _, err := Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
}
