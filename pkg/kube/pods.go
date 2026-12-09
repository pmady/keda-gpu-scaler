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

// Package kube is a minimal Kubernetes API client for the one call the
// scaler needs: listing pod names by label selector. It avoids pulling in
// client-go for a single GET.
package kube

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	requestTimeout    = 5 * time.Second
	maxErrorBody      = 512
)

// PodLister lists pods by label selector.
type PodLister struct {
	baseURL   string
	tokenFile string
	client    *http.Client
}

// NewInClusterPodLister builds a lister from the pod's service account, the
// same way client-go's in-cluster config does.
func NewInClusterPodLister() (*PodLister, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in a cluster: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT must be set")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("no certificates in %s/ca.crt", serviceAccountDir)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return NewPodLister("https://"+net.JoinHostPort(host, port), serviceAccountDir+"/token", &http.Client{Transport: transport}), nil
}

// NewPodLister builds a lister for the API server at baseURL. The bearer
// token is re-read from tokenFile on every call, because the kubelet rotates
// projected service account tokens.
func NewPodLister(baseURL, tokenFile string, client *http.Client) *PodLister {
	return &PodLister{baseURL: strings.TrimRight(baseURL, "/"), tokenFile: tokenFile, client: client}
}

type podList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	} `json:"items"`
}

// PodNames returns the names of the pods in namespace that match selector,
// a Kubernetes label selector such as "app=vllm,tier in (gpu)". The API
// server validates the selector.
func (l *PodLister) PodNames(ctx context.Context, namespace, selector string) (map[string]bool, error) {
	if namespace == "" {
		return nil, fmt.Errorf("namespace is required")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	u := fmt.Sprintf("%s/api/v1/namespaces/%s/pods?labelSelector=%s",
		l.baseURL, url.PathEscape(namespace), url.QueryEscape(selector))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	token, err := os.ReadFile(l.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")

	resp, err := l.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list pods in %s: %w", namespace, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, fmt.Errorf("list pods in %s with selector %q: %s: %s",
			namespace, selector, resp.Status, strings.TrimSpace(string(body)))
	}

	var list podList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode pod list: %w", err)
	}
	names := make(map[string]bool, len(list.Items))
	for _, item := range list.Items {
		names[item.Metadata.Name] = true
	}
	return names, nil
}
