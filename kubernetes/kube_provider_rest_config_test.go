package kubernetes

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mitchellh/go-homedir"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	restclient "k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// TestKubeProvider_ToRESTConfigReturnsCopy checks that a caller can change the
// returned config, as cli-runtime does, without affecting the provider or
// another caller.
func TestKubeProvider_ToRESTConfigReturnsCopy(t *testing.T) {
	p := &KubeProvider{RestConfig: restclient.Config{
		Host: "https://example.invalid",
		ExecProvider: &clientcmdapi.ExecConfig{
			Command: "get-token",
			Config:  &runtime.Unknown{Raw: []byte(`{"audience":"test"}`)},
		},
	}}

	first, err := p.ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}

	first.APIPath = "/apis"
	first.GroupVersion = &schema.GroupVersion{Group: "cert-manager.io", Version: "v1"}
	first.ExecProvider.Config = nil

	for name, cfg := range map[string]*restclient.Config{"provider": &p.RestConfig, "second caller": second} {
		if cfg.APIPath != "" || cfg.GroupVersion != nil {
			t.Errorf("%s config was modified: APIPath=%q GroupVersion=%v", name, cfg.APIPath, cfg.GroupVersion)
		}
		if cfg.Host != "https://example.invalid" {
			t.Errorf("%s config has Host %q", name, cfg.Host)
		}
		if cfg.ExecProvider == nil || cfg.ExecProvider.Config == nil {
			t.Errorf("%s config lost its ExecProvider cluster config", name)
		}
	}
}

// TestApplyManifest_ConcurrentAPIGroups applies core and cert-manager.io
// objects in parallel through one provider, and checks that every PATCH goes to
// the API group in its manifest.
func TestApplyManifest_ConcurrentAPIGroups(t *testing.T) {
	// Isolate the on-disk discovery cache. go-homedir caches the home directory
	// for the whole process, so reset it for the override to take effect.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	homedir.Reset()
	t.Cleanup(homedir.Reset)

	const (
		pvcPath  = "/api/v1/namespaces/ns/persistentvolumeclaims/data"
		certPath = "/apis/cert-manager.io/v1/namespaces/ns/certificates/tls"
		pvcYAML  = "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: data\n  namespace: ns\n"
		certYAML = "apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: tls\n  namespace: ns\n"
	)
	responses := map[string]string{
		"/api":                     `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis":                    `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"cert-manager.io","versions":[{"groupVersion":"cert-manager.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"cert-manager.io/v1","version":"v1"}}]}`,
		"/api/v1":                  `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[{"name":"persistentvolumeclaims","namespaced":true,"kind":"PersistentVolumeClaim","verbs":["get","patch"]}]}`,
		"/apis/cert-manager.io/v1": `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"cert-manager.io/v1","resources":[{"name":"certificates","namespaced":true,"kind":"Certificate","verbs":["get","patch"]}]}`,
		pvcPath:                    `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"ns","uid":"1"}}`,
		certPath:                   `{"apiVersion":"cert-manager.io/v1","kind":"Certificate","metadata":{"name":"tls","namespace":"ns","uid":"2"}}`,
	}

	var mu sync.Mutex
	misrouted := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, ok := responses[r.URL.Path]
		if !ok {
			if strings.Contains(r.URL.Path, "/namespaces/") {
				mu.Lock()
				misrouted[r.Method+" "+r.URL.Path]++
				mu.Unlock()
			}
			w.WriteHeader(http.StatusNotFound)
			body = `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`
		}
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	// Each round uses a new provider, so its applies start together after one
	// shared discovery, which is when they are most likely to overlap.
	for range 200 {
		p := &KubeProvider{RestConfig: restclient.Config{Host: srv.URL, QPS: -1}}
		var wg sync.WaitGroup
		for _, body := range []string{pvcYAML, pvcYAML, certYAML} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := ApplyManifest(context.Background(), p, ApplyManifestOptions{
					YAMLBody:        body,
					ServerSideApply: true,
					FieldManager:    "Terraform",
					Timeout:         time.Minute,
				})
				if err != nil {
					t.Errorf("apply failed: %v", err)
				}
			}()
		}
		wg.Wait()
		if t.Failed() {
			break
		}
	}
	if len(misrouted) > 0 {
		t.Errorf("requests sent to the wrong API group: %v", misrouted)
	}
}
