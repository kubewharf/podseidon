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

package budgetdispatcher

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"sync"

	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	policyv1client "k8s.io/client-go/kubernetes/typed/policy/v1"

	"github.com/kubewharf/podseidon/util/errors"
)

// PDBClient uses an injected policy/v1 client or discovers the native PDB API.
// Injected clients own version adaptation; native clients retain beta support.
type PDBClient struct {
	// client supplies native discovery and beta requests; nil for injected clients.
	client kubernetes.Interface
	// policyV1 supplies v1 requests, optionally adapted by the caller's transport.
	policyV1 policyv1client.PolicyV1Interface
	// mutex serializes discovery and protects the cached version.
	mutex sync.Mutex
	// version caches successful discovery only; empty means discover on retry.
	version string
}

// NewPDBClient creates one adapter shared by the existing aggregator workers.
func NewPDBClient(client kubernetes.Interface) *PDBClient {
	return &PDBClient{client: client, policyV1: client.PolicyV1(), mutex: sync.Mutex{}, version: ""}
}

// NewPDBClientWithPolicyV1 leaves wire-version adaptation to the injected client.
// Unlike NewPDBClient, it performs no discovery or automatic API fallback.
// Internal consumers can wrap their transport without adding that dependency
// to Podseidon; GET and PATCH still use the same policy/v1 client.
func NewPDBClientWithPolicyV1(client policyv1client.PolicyV1Interface) *PDBClient {
	return &PDBClient{client: nil, policyV1: client, mutex: sync.Mutex{}, version: "policy/v1"}
}

func (client *PDBClient) apiVersion() (string, error) {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	if client.version != "" {
		return client.version, nil
	}
	for _, version := range []string{"policy/v1", "policy/v1beta1"} {
		resources, err := client.client.Discovery().ServerResourcesForGroupVersion(version)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			// Forbidden and transient failures must retry, not select another API.
			return "", errors.TagWrapf("BudgetDiscoverPDB", err, "discover %s", version)
		}
		if resources != nil {
			for _, resource := range resources.APIResources {
				if resource.Name == "poddisruptionbudgets" {
					client.version = version
					return version, nil
				}
			}
		}
	}
	return "", errors.TagErrorf("BudgetDiscoverPDB", "member serves no supported PDB API")
}

// isMissingPDB distinguishes a deliberately absent object from an unavailable
// API endpoint. Treating both 404s as missing would silently disable publication.
func isMissingPDB(err error, name string) bool {
	var status apierrors.APIStatus
	return apierrors.IsNotFound(err) && stderrors.As(err, &status) &&
		status.Status().Details != nil && status.Status().Details.Name == name &&
		status.Status().Details.Kind == "poddisruptionbudgets"
}

func (client *PDBClient) resetUnavailableVersion(version string, err error, name string) {
	if client.client == nil || !apierrors.IsNotFound(err) || isMissingPDB(err, name) {
		return
	}
	client.mutex.Lock()
	defer client.mutex.Unlock()
	if client.version == version {
		// Rediscover after an API removal during a cluster upgrade.
		client.version = ""
	}
}

func (client *PDBClient) get(ctx context.Context, namespace, name string) (*policyv1.PodDisruptionBudget, string, error) {
	version, err := client.apiVersion()
	if err != nil {
		return nil, "", err
	}
	if version == "policy/v1" {
		pdb, err := client.policyV1.PodDisruptionBudgets(namespace).Get(ctx, name, metav1.GetOptions{})
		client.resetUnavailableVersion(version, err, name)
		if err != nil {
			return nil, version, errors.TagWrapf("BudgetGetPDB", err, "get member PDB")
		}
		return pdb, version, nil
	}
	pdb, err := client.client.PolicyV1beta1().PodDisruptionBudgets(namespace).Get(ctx, name, metav1.GetOptions{})
	client.resetUnavailableVersion(version, err, name)
	if err != nil {
		return nil, version, errors.TagWrapf("BudgetGetPDB", err, "get member PDB")
	}
	// Convert only for the ownership/selector callback. Never write converted
	// spec or status: empty selector semantics differ between beta and v1.
	body, err := json.Marshal(pdb)
	if err != nil {
		return nil, version, errors.TagWrapf("BudgetConvertPDB", err, "encode beta PDB")
	}
	converted := &policyv1.PodDisruptionBudget{}
	if err := json.Unmarshal(body, converted); err != nil {
		return nil, version, errors.TagWrapf("BudgetConvertPDB", err, "decode beta PDB")
	}
	return converted, version, nil
}

func (client *PDBClient) patch(ctx context.Context, namespace, name, version string, body []byte) error {
	var err error
	// Use the GET's API version even if another worker invalidated discovery.
	if version == "policy/v1" {
		_, err = client.policyV1.PodDisruptionBudgets(namespace).
			Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	} else {
		_, err = client.client.PolicyV1beta1().PodDisruptionBudgets(namespace).
			Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	}
	client.resetUnavailableVersion(version, err, name)
	if err != nil {
		return errors.TagWrapf("BudgetPatchPDB", err, "patch member budget")
	}
	return nil
}
