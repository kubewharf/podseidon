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

package kube

import (
	"context"
	"flag"

	"k8s.io/client-go/rest"

	"github.com/kubewharf/podseidon/util/component"
	"github.com/kubewharf/podseidon/util/errors"
	"github.com/kubewharf/podseidon/util/util"
)

// ConfigAdapter adapts a private configuration before any client is built.
// An empty clusterName identifies a derived endpoint.
type ConfigAdapter func(clusterName ClusterName, config *rest.Config) (*rest.Config, error)

// ConfigAdapterFactory constructs an adapter shared by all cluster clients.
type ConfigAdapterFactory func() (ConfigAdapter, error)

type configAdapterArgs struct {
	factory  *ConfigAdapterFactory
	conflict bool
}

// NewConfigAdapter registers an optional factory. Repeated registrations must
// reuse the same pointer. A non-nil factory overrides default dependency requests
// regardless of registration order; conflicting factories fail initialization.
func NewConfigAdapter(factory *ConfigAdapterFactory) component.Declared[ConfigAdapter] {
	return component.Declare(
		func(configAdapterArgs) string { return "kube-config-adapter" },
		func(configAdapterArgs, *flag.FlagSet) util.Empty { return util.Empty{} },
		func(configAdapterArgs, *component.DepRequests) util.Empty { return util.Empty{} },
		func(_ context.Context, args configAdapterArgs, _ util.Empty, _ util.Empty) (*ConfigAdapter, error) {
			if args.conflict {
				return nil, errors.TagErrorf("ConfigAdapterConflict", "multiple Kubernetes config adapter factories registered")
			}

			var adapter ConfigAdapter
			if args.factory != nil {
				if *args.factory == nil {
					return nil, errors.TagErrorf("ConfigAdapterFactory", "Kubernetes config adapter factory is nil")
				}
				var err error
				adapter, err = (*args.factory)()
				if err != nil {
					return nil, errors.TagWrapf("ConfigAdapterFactory", err, "initialize Kubernetes config adapter")
				}
				if adapter == nil {
					return nil, errors.TagErrorf("ConfigAdapterFactory", "Kubernetes config adapter factory returned nil")
				}
			}

			return &adapter, nil
		},
		component.Lifecycle[configAdapterArgs, util.Empty, util.Empty, ConfigAdapter]{
			Start: nil, Join: nil, HealthChecks: nil,
		},
		func(data *component.Data[configAdapterArgs, util.Empty, util.Empty, ConfigAdapter]) ConfigAdapter {
			return *data.State
		},
	).WithMergeFn(func(previous *configAdapterArgs, _ *util.Empty, _ *component.DepRequests) {
		if factory == nil {
			return
		}
		if previous.factory != nil && previous.factory != factory {
			previous.conflict = true
			return
		}
		previous.factory = factory
	})(configAdapterArgs{factory: factory, conflict: false})
}

func adaptConfig(adapter ConfigAdapter, clusterName ClusterName, config *rest.Config) (*rest.Config, error) {
	config = rest.CopyConfig(config)
	if adapter == nil {
		return config, nil
	}
	adapted, err := adapter(clusterName, config)
	if err != nil {
		return nil, errors.TagWrapf("AdaptConfig", err, "adapt Kubernetes endpoint %q", config.Host)
	}
	if adapted == nil {
		return nil, errors.TagErrorf("AdaptConfig", "Kubernetes config adapter returned nil for %q", config.Host)
	}
	return adapted, nil
}
