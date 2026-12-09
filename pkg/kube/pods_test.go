/*
Copyright 2026 The keda-gpu-scaler Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeToken(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPodNames(t *testing.T) {
	var gotPath, gotSelector, gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotSelector = r.URL.Query().Get("labelSelector")
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"kind":"PodList","items":[
			{"metadata":{"name":"vllm-0","labels":{"app":"vllm"}}},
			{"metadata":{"name":"vllm-1"}}]}`))
	}))
	defer srv.Close()

	l := NewPodLister(srv.URL, writeToken(t, "secret-token"), srv.Client())
	names, err := l.PodNames(context.Background(), "ml", "app=vllm,tier in (gpu)")
	if err != nil {
		t.Fatalf("PodNames: %v", err)
	}
	if want := map[string]bool{"vllm-0": true, "vllm-1": true}; !reflect.DeepEqual(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if gotPath != "/api/v1/namespaces/ml/pods" {
		t.Errorf("path = %q", gotPath)
	}
	if gotSelector != "app=vllm,tier in (gpu)" {
		t.Errorf("labelSelector = %q", gotSelector)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
}

func TestPodNamesReportsAPIErrors(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`pods is forbidden: User "system:serviceaccount:keda:keda-gpu-scaler" cannot list resource "pods"`))
	}))
	defer srv.Close()

	l := NewPodLister(srv.URL, writeToken(t, "t"), srv.Client())
	_, err := l.PodNames(context.Background(), "ml", "app=vllm")
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "cannot list") {
		t.Errorf("err = %v, want a 403 that includes the API server's message", err)
	}
}

func TestPodNamesRequiresNamespace(t *testing.T) {
	l := NewPodLister("https://example.invalid", "/nonexistent", http.DefaultClient)
	if _, err := l.PodNames(context.Background(), "", "app=vllm"); err == nil {
		t.Error("expected an error for an empty namespace")
	}
}

func TestNewInClusterPodListerOutsideCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	if _, err := NewInClusterPodLister(); err == nil {
		t.Error("expected an error outside a cluster")
	}
}
