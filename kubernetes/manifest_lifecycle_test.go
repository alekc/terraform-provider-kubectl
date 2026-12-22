package kubernetes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alekc/terraform-provider-kubectl/yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery/cached/memory"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

// TestLegacyDuplicateKeyState reads and deletes a ConfigMap whose stored
// body repeats a key, as provider 3.0.1 and earlier accepted.
func TestLegacyDuplicateKeyState(t *testing.T) {
	const body = `apiVersion: v1
kind: ConfigMap
metadata:
  name: duplicate-key
  namespace: default
data:
  tags: old
  tags: new
`
	_, err := yaml.ParseYAML(body)
	require.Error(t, err, "new configuration must still reject duplicate keys")

	var (
		mu      sync.Mutex
		methods []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		assert.Equal(t, "/api/v1/namespaces/default/configmaps/duplicate-key", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"duplicate-key","namespace":"default","uid":"test-uid"},"data":{"tags":"new"}}`))
	}))
	defer server.Close()

	discovery := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	discovery.Resources = []*meta_v1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []meta_v1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true}},
	}}
	provider := &KubeProvider{RestConfig: rest.Config{Host: server.URL}}
	provider.discoveryOnce.Do(func() {
		provider.discoveryClient = memory.NewMemCacheClient(discovery)
	})

	result, err := ReadManifest(context.Background(), provider, ReadManifestOptions{YAMLBody: body})
	require.NoError(t, err)
	require.True(t, result.Found)
	assert.Equal(t, []string{`line 8: mapping key "tags" already defined at line 7`},
		result.DuplicateKeys, "the caller needs the keys to warn")
	assert.Equal(t, "test-uid", result.LiveUID)
	assert.Empty(t, result.Drift, "the last duplicate value must match the previously applied object")

	err = DeleteManifest(context.Background(), provider, DeleteManifestOptions{YAMLBody: body})
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{http.MethodGet, http.MethodDelete}, methods)
}

// TestObfuscateForLog_DuplicateKeySecret keeps the Delete / Apply debug log
// masked for a Secret body that repeats a key.
func TestObfuscateForLog_DuplicateKeySecret(t *testing.T) {
	const body = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\nstringData:\n  password: old\n  password: supersecret\n"
	out := obfuscateForLog(body, "", nil)
	assert.NotContains(t, out, "supersecret")
	assert.Contains(t, out, "(sensitive value)")
}

// TestApplyManifestDuplicateKeys checks that ApplyManifest only parses a
// repeated mapping key when the caller opts in, and that the opt-in sends
// the last value: the server sees requests for `second`, never `first`.
// (Not `x`/`y`: yaml.v2, like 3.0.1, reads a bare `y` as a YAML 1.1 bool.)
func TestApplyManifestDuplicateKeys(t *testing.T) {
	const body = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n  name: second\n"
	_, err := ApplyManifest(context.Background(), nil, ApplyManifestOptions{YAMLBody: body})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already defined")
	assert.Contains(t, err.Error(), "Remove the duplicate key")

	var (
		mu    sync.Mutex
		paths []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		http.Error(w, "stop here", http.StatusInternalServerError)
	}))
	defer server.Close()
	discovery := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	discovery.Resources = []*meta_v1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []meta_v1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true}},
	}}
	provider := &KubeProvider{RestConfig: rest.Config{Host: server.URL}}
	provider.discoveryOnce.Do(func() {
		provider.discoveryClient = memory.NewMemCacheClient(discovery)
	})
	_, err = ApplyManifest(context.Background(), provider, ApplyManifestOptions{YAMLBody: body, AllowDuplicateKeys: true})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "failed to parse kubernetes resource")
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, paths, "the apply must reach the server")
	for _, p := range paths {
		assert.True(t, strings.HasSuffix(p, "/configmaps/second"), "unexpected request %s", p)
	}
}

// TestReadManifestRejectsMalformedState keeps a body that is not valid YAML
// an error on Read, so the tolerant parse cannot swallow it.
func TestReadManifestRejectsMalformedState(t *testing.T) {
	_, err := ReadManifest(context.Background(), nil, ReadManifestOptions{YAMLBody: "metadata: ["})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse kubernetes resource")
}

// TestObfuscateForLog_SecretDefaults locks in the default behaviour
// that drives #308: a Secret v1 manifest with no explicit
// sensitive_fields still has its data / stringData values replaced by
// the placeholder, so the [DEBUG] log path cannot leak the values.
func TestObfuscateForLog_SecretDefaults(t *testing.T) {
	const yamlBody = `apiVersion: v1
kind: Secret
metadata:
  name: leak-demo
  namespace: default
stringData:
  password: supersecret
data:
  api_token: dG9wc2VjcmV0
`
	out := obfuscateForLog(yamlBody, "", nil)

	require.Contains(t, out, "(sensitive value)", "obfuscation placeholder must appear")
	assert.NotContains(t, out, "supersecret",
		"raw stringData value must not appear in the log payload")
	assert.NotContains(t, out, "dG9wc2VjcmV0",
		"raw data value must not appear in the log payload")
	// metadata.name is not sensitive and should round-trip so the
	// operator can still identify which manifest the log refers to.
	assert.Contains(t, out, "leak-demo")
}

// TestObfuscateForLog_CustomFields exercises the explicit
// sensitive_fields path (any Kind, any apiVersion).
func TestObfuscateForLog_CustomFields(t *testing.T) {
	const yamlBody = `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
data:
  api_key: hunter2
  log_level: info
`
	out := obfuscateForLog(yamlBody, "", []string{"data.api_key"})

	assert.NotContains(t, out, "hunter2",
		"sensitive_fields path must replace the value")
	assert.Contains(t, out, "log_level: info",
		"non-sensitive sibling values must round-trip")
}

// TestObfuscateForLog_BlankEntriesDontSuppressSecretDefault covers the
// CodeRabbit follow-up to #308: a misconfigured sensitive_fields list
// like [""] previously made `len(fields) != 0` in BuildObfuscatedYAML,
// silently skipping the Secret v1 default ("data" + "stringData") and
// leaking the very payload the masking exists to hide. With the
// NormalizeSensitiveFields fix, blank-only input collapses to nil and
// the default re-activates.
func TestObfuscateForLog_BlankEntriesDontSuppressSecretDefault(t *testing.T) {
	const yamlBody = `apiVersion: v1
kind: Secret
metadata:
  name: leak-demo
  namespace: default
stringData:
  password: supersecret
`
	for name, in := range map[string][]string{
		"single empty":     {""},
		"whitespace only":  {"   ", "\t"},
		"mixed empty real": {"", "   "},
	} {
		t.Run(name, func(t *testing.T) {
			out := obfuscateForLog(yamlBody, "", in)
			assert.NotContains(t, out, "supersecret",
				"blank-only sensitive_fields must still trigger Secret v1 default masking, got: %q", out)
			assert.Contains(t, out, "(sensitive value)")
		})
	}
}

// TestNormalizeSensitiveFields exercises the exported normalizer
// directly: empties / whitespace / nil collapse to nil; real entries
// pass through unchanged.
func TestNormalizeSensitiveFields(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, nil},
		{"empty slice", []string{}, nil},
		{"single empty", []string{""}, nil},
		{"whitespace only", []string{"  ", "\t\n"}, nil},
		{"real entry", []string{"data.password"}, []string{"data.password"}},
		{"real + blank", []string{"data.password", ""}, []string{"data.password"}},
		{"blank + real", []string{"", "data.token"}, []string{"data.token"}},
		{"two reals", []string{"a", "b"}, []string{"a", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeSensitiveFields(tc.in))
		})
	}
}

// TestObfuscateForLog_FailsClosed covers the security-critical fallback:
// a malformed sensitive_fields path makes BuildObfuscatedYAML return an
// error, and the helper must NOT emit the raw body in that case.
func TestObfuscateForLog_FailsClosed(t *testing.T) {
	const yamlBody = `apiVersion: v1
kind: Secret
metadata:
  name: leak-demo
stringData:
  password: supersecret
`
	// Path that resolves to a scalar rather than a map; BuildObfuscatedYAML
	// rejects this with "only map values are supported".
	out := obfuscateForLog(yamlBody, "", []string{"stringData.password.deeper"})

	assert.NotContains(t, out, "supersecret",
		"fail-closed: raw body must be suppressed when obfuscation errors")
	assert.True(t,
		strings.Contains(out, "obfuscation failed") &&
			strings.Contains(out, "body suppressed"),
		"placeholder must mention both 'obfuscation failed' and 'body suppressed', got: %q",
		out)
}

// TestObfuscatedYAMLErrorOmitsValue checks a sensitive_fields path through a
// plain value is reported without that value.
func TestObfuscatedYAMLErrorOmitsValue(t *testing.T) {
	_, err := BuildObfuscatedYAML("apiVersion: v1\nkind: Secret\nmetadata:\n  name: x\nstringData:\n  password: s3cret\n",
		"", []string{"stringData.password.child"})
	require.ErrorContains(t, err, `"stringData.password.child"`)
	assert.NotContains(t, err.Error(), "s3cret")
}
