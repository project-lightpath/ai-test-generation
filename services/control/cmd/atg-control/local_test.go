package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalDevelopmentConfigurationIsLoopbackOnly(t *testing.T) {
	for _, address := range []string{"127.0.0.1:8081", "[::1]:8081"} {
		_, actual, err := serverConfiguration("local-development", address)
		if err != nil || actual != address {
			t.Fatalf("local address %q: actual=%q err=%v", address, actual, err)
		}
	}
	for _, address := range []string{":8081", "0.0.0.0:8081", "localhost:8081", "127.0.0.1:0"} {
		if _, _, err := serverConfiguration("local-development", address); err == nil {
			t.Fatalf("accepted %q", address)
		}
	}
}

func TestLocalRuntimeRegistersProtectedQualityRoutes(t *testing.T) {
	databaseURL := os.Getenv("ATG_TEST_DATABASE_URL")
	profile := os.Getenv("ATG_TEST_LOCALWORKER_PROFILE")
	if databaseURL == "" || profile == "" || os.Getenv("ATG_TEST_LOCALWORKER_OCI") != "1" {
		t.Skip("requires the PostgreSQL, workload profile, and OCI opt-ins")
	}
	const token = "local-runtime-quality-test-only"
	settings := map[string]string{
		"ATG_DATABASE_URL": databaseURL, "ATG_ARTIFACT_ROOT": t.TempDir(), "ATG_LOCAL_PROFILE": profile,
		"ATG_DEVELOPMENT_BEARER_TOKEN": token, "ATG_LOCAL_ENGINE": "podman",
		"ATG_LOCAL_IMAGE": "localhost/atg-java17-maven-v3:local", "ATG_LOCAL_INPUT_MODE": "artifact_input",
	}
	runtime, err := newLocalRuntime(t.Context(), func(key string) string { return settings[key] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	handler := runtime.service.Handler()
	const path = "/execution-pairs/missing-runtime-test-pair/quality/missing-runtime-test-decision"
	for _, test := range []struct {
		credential string
		want       int
	}{{"", http.StatusUnauthorized}, {"Bearer incorrect", http.StatusUnauthorized}, {"Bearer " + token, http.StatusNotFound}} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", test.credential)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != test.want {
			t.Fatalf("quality read status %d, want %d: %s", w.Code, test.want, w.Body)
		}
	}
}

func TestLocalDevelopmentRequiresExplicitDependenciesBeforeStartup(t *testing.T) {
	settings := map[string]string{
		"ATG_DATABASE_URL":             "postgres://unused",
		"ATG_ARTIFACT_ROOT":            "unused",
		"ATG_LOCAL_PROFILE":            "unused",
		"ATG_DEVELOPMENT_BEARER_TOKEN": strings.Repeat("x", 32),
	}
	for _, key := range []string{"ATG_DATABASE_URL", "ATG_ARTIFACT_ROOT", "ATG_LOCAL_PROFILE", "ATG_DEVELOPMENT_BEARER_TOKEN"} {
		t.Run(key, func(t *testing.T) {
			_, err := newLocalRuntime(context.Background(), func(name string) string {
				if name == key {
					return ""
				}
				return settings[name]
			}, nil)
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("missing %s: %v", key, err)
			}
		})
	}
	settings["ATG_DEVELOPMENT_BEARER_TOKEN"] = "too-short"
	if _, err := newLocalRuntime(context.Background(), func(name string) string { return settings[name] }, nil); err == nil || !strings.Contains(err.Error(), "bearer token") {
		t.Fatalf("weak token: %v", err)
	}
}

func TestLocalQualityApprovalErrorsAreBoundedCategories(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const approval = `{"approved_profile_digest":"` + digest + `","decision_id":"test-decision","reviewer":{"identity":{"kind":"person","id":"test-reviewer"},"role":"reviewer","authorization_ref":"test-auth"}}`
	for _, test := range []struct {
		name, body, category string
		disabled, noPair     bool
	}{
		{name: "valid", body: approval},
		{name: "missing", category: "file missing"},
		{name: "read", category: "read failed"},
		{name: "oversized", body: strings.Repeat("s", 8193), category: "size limit exceeded"},
		{name: "decode", body: `{"credential":"secret-sentinel",`, category: "decode failed"},
		{name: "mode", body: approval, disabled: true, category: "model generation required"},
		{name: "profile", body: approval, noPair: true, category: "differential profile required"},
		{name: "digest", body: strings.ReplaceAll(approval, digest, "secret-sentinel"), category: "profile digest mismatch"},
		{name: "attribution", body: strings.ReplaceAll(approval, "test-decision", ""), category: "attribution missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "secret-path-sentinel.json")
			if test.name == "read" {
				filename = filepath.Dir(filename)
			} else if test.name != "missing" {
				if err := os.WriteFile(filename, []byte(test.body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			actual, err := loadLocalQualityApproval(filename, digest, !test.disabled, !test.noPair)
			if test.category == "" {
				if err != nil || actual == nil || actual.DecisionID != "test-decision" || actual.ApprovedProfileDigest != digest {
					t.Fatalf("valid approval: %#v, %v", actual, err)
				}
			} else if actual != nil || err == nil || err.Error() != "local quality approval: "+test.category {
				t.Fatalf("category %q: %#v, %v", test.category, actual, err)
			}
		})
	}
	if actual, err := loadLocalQualityApproval("", digest, false, false); err != nil || actual != nil {
		t.Fatalf("optional approval was required: %#v, %v", actual, err)
	}
}
