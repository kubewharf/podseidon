// Copyright 2026 The Podseidon Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kube_test

import (
	"flag"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/kubewharf/podseidon/util/cmd"
	"github.com/kubewharf/podseidon/util/component"
	"github.com/kubewharf/podseidon/util/errors"
	"github.com/kubewharf/podseidon/util/kube"
	"github.com/kubewharf/podseidon/util/util"
)

func TestConfigAdapterRegistration(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{true, false} {
		t.Run(map[bool]string{true: "provider-first", false: "provider-last"}[first], func(t *testing.T) {
			t.Parallel()
			calls := 0
			factory := kube.ConfigAdapterFactory(func() (kube.ConfigAdapter, error) {
				calls++
				return func(_ kube.ClusterName, config *rest.Config) (*rest.Config, error) {
					config.UserAgent = "adapted"
					return config, nil
				}, nil
			})
			requests := []func(*component.DepRequests){
				component.RequireDep(kube.NewConfigAdapter(nil)),
				component.RequireDep(kube.NewConfigAdapter(&factory)),
				component.RequireDep(kube.NewConfigAdapter(&factory)),
			}
			if first {
				requests[0], requests[1] = requests[1], requests[0]
			}
			components := component.ResolveList(requests)
			for _, comp := range components {
				comp.Component.AddFlags(flag.NewFlagSet(comp.Name, flag.ContinueOnError))
				require.NoError(t, comp.Component.Init(t.Context()))
			}
			require.Equal(t, 1, calls)
			adapter := component.ApiFromMap[kube.ConfigAdapter](component.NamedComponentsToApiMap(components), "kube-config-adapter")
			adapted, err := adapter("worker", new(rest.Config))
			require.NoError(t, err)
			require.Equal(t, "adapted", adapted.UserAgent)
		})
	}
}

func TestConfigAdapterFactoryFailures(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"error", "nil-adapter", "nil-factory", "conflict", "default"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			factory := kube.ConfigAdapterFactory(func() (kube.ConfigAdapter, error) {
				if scenario == "error" {
					return nil, errors.TagErrorf("TestFactory", "factory failed")
				}
				//nolint:nilnil // Verify that a successful factory returning no adapter is rejected.
				return nil, nil
			})
			if scenario == "nil-factory" {
				factory = nil
			}
			pointer := &factory
			if scenario == "default" {
				pointer = nil
			}
			requests := []func(*component.DepRequests){component.RequireDep(kube.NewConfigAdapter(pointer))}
			if scenario == "conflict" {
				other := factory
				requests = append(requests, component.RequireDep(kube.NewConfigAdapter(&other)))
			}
			for _, comp := range component.ResolveList(requests) {
				comp.Component.AddFlags(flag.NewFlagSet(comp.Name, flag.ContinueOnError))
				err := comp.Component.Init(t.Context())
				if scenario == "default" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
		})
	}
}

type recordingTransport struct {
	prefix string
}

func (transport recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	//nolint:exhaustruct // Only response fields consumed by transport verification are needed.
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{}, Request: request,
		Body: io.NopCloser(strings.NewReader(transport.prefix + request.Header.Get("X-Original"))),
	}, nil
}

type originalTransport struct {
	next http.RoundTripper
}

func (transport originalTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("X-Original", "original")
	//nolint:wrapcheck // Preserve the test transport result.
	return transport.next.RoundTrip(request)
}

func TestAdaptedClientsAndDerivedEndpoint(t *testing.T) {
	t.Parallel()
	var names []kube.ClusterName
	factory := kube.ConfigAdapterFactory(func() (kube.ConfigAdapter, error) {
		return func(name kube.ClusterName, config *rest.Config) (*rest.Config, error) {
			names = append(names, name)
			require.NotContains(t, config.UserAgent, "-adapted", "derived config must not inherit parent adaptation")
			config.UserAgent += "-adapted"
			config.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return originalTransport{next: next}
			})
			config.Transport = recordingTransport{prefix: config.Host + "/"}
			return config, nil
		}, nil
	})
	api := cmd.MockStartupWithCliArgs(t.Context(), []func(*component.DepRequests){
		component.ApiOnly("kube-metrics", util.Empty{}),
		component.RequireDep(kube.NewClient(kube.ClientArgs{ClusterName: "worker"})),
		component.RequireDep(kube.NewConfigAdapter(&factory)),
	}, []string{"--worker-kube-master=https://worker.example.invalid"})
	client := component.ApiFromMap[*kube.Client](api, "worker-kube")
	require.Equal(t, []kube.ClusterName{"worker"}, names)
	require.Contains(t, client.RestConfig().UserAgent, "-adapted")
	copied := client.RestConfig()
	copied.Host = "https://mutated.example.invalid"
	require.Equal(t, "https://worker.example.invalid", client.RestConfig().Host)
	derived, err := client.RestConfigForHost("https://cell.example.invalid")
	require.NoError(t, err)
	require.Equal(t, []kube.ClusterName{"worker", ""}, names)
	require.Equal(t, client.RestConfig().UserAgent, derived.UserAgent)
	transport, err := rest.TransportFor(derived)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, derived.Host+"/check", nil)
	require.NoError(t, err)
	response, err := transport.RoundTrip(request)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, derived.Host+"/original", string(body))
	require.NotNil(t, client.NativeClientSet())
	require.NotNil(t, client.PodseidonClientSet())
}

func TestDerivedAdapterFailures(t *testing.T) {
	t.Parallel()
	for _, failWithError := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil-config", true: "error"}[failWithError], func(t *testing.T) {
			t.Parallel()
			factory := kube.ConfigAdapterFactory(func() (kube.ConfigAdapter, error) {
				return func(name kube.ClusterName, config *rest.Config) (*rest.Config, error) {
					if name != "" {
						return config, nil
					}
					if failWithError {
						return nil, errors.TagErrorf("TestAdapter", "adaptation failed")
					}
					//nolint:nilnil // Verify that an adapter returning no configuration is rejected.
					return nil, nil
				}, nil
			})
			api := cmd.MockStartupWithCliArgs(t.Context(), []func(*component.DepRequests){
				component.ApiOnly("kube-metrics", util.Empty{}),
				component.RequireDep(kube.NewClient(kube.ClientArgs{ClusterName: "worker"})),
				component.RequireDep(kube.NewConfigAdapter(&factory)),
			}, []string{"--worker-kube-master=https://worker.example.invalid"})
			client := component.ApiFromMap[*kube.Client](api, "worker-kube")
			config, err := client.RestConfigForHost("https://cell.example.invalid")
			require.Error(t, err)
			require.Nil(t, config)
			require.Equal(t, "https://worker.example.invalid", client.RestConfig().Host)
		})
	}
}

func TestClientAdapterFailures(t *testing.T) {
	t.Parallel()
	for _, failWithError := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil-config", true: "error"}[failWithError], func(t *testing.T) {
			t.Parallel()
			factory := kube.ConfigAdapterFactory(func() (kube.ConfigAdapter, error) {
				return func(_ kube.ClusterName, _ *rest.Config) (*rest.Config, error) {
					if failWithError {
						return nil, errors.TagErrorf("TestAdapter", "adaptation failed")
					}
					//nolint:nilnil // A nil configuration must abort client initialization.
					return nil, nil
				}, nil
			})
			components := component.ResolveList([]func(*component.DepRequests){
				component.ApiOnly("kube-metrics", util.Empty{}),
				component.RequireDep(kube.NewClient(kube.ClientArgs{ClusterName: "worker"})),
				component.RequireDep(kube.NewConfigAdapter(&factory)),
			})
			for _, comp := range components {
				fs := flag.NewFlagSet(comp.Name, flag.ContinueOnError)
				comp.Component.AddFlags(fs)
				if comp.Name == "worker-kube" {
					require.NoError(t, fs.Set("master", "https://worker.example.invalid"))
					err := comp.Component.Init(t.Context())
					require.Error(t, err)
					require.Contains(t, err.Error(), "adapt")
				} else {
					require.NoError(t, comp.Component.Init(t.Context()))
				}
			}
		})
	}
}
