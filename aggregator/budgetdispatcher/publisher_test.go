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

package budgetdispatcher_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"

	podseidonv1a1 "github.com/kubewharf/podseidon/apis/v1alpha1"

	"github.com/kubewharf/podseidon/util/optional"
	pprutil "github.com/kubewharf/podseidon/util/podprotector"

	"github.com/kubewharf/podseidon/aggregator/budgetdispatcher"
)

const (
	managed = "podseidon.kubewharf.io/managed"
	quota   = "podseidon.kubewharf.io/fed-disruption-allowed"
)

type snapshot struct {
	pprutil.IndexedInformer
	object optional.Optional[*podseidonv1a1.PodProtector]
	err    error
}

func (informer snapshot) Get(_ pprutil.PodProtectorKey) (optional.Optional[*podseidonv1a1.PodProtector], error) {
	return informer.object, informer.err
}

func TestDispatchBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		available int32
		minimum   int32
		expected  string
	}{
		{"global surplus", 8, 3, "5"},
		{"equal", 3, 3, "0"},
		{"deficit", 2, 3, "0"},
		{"negative estimate", -1, 3, "0"},
		{"maximum", math.MaxInt32, 0, "2147483647"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ppr, pdb, informer := dispatchFixture()
			mapping := dispatchMapping()
			ppr.Status.Summary.EstimatedAvailable = tc.available
			ppr.Spec.MinAvailable = tc.minimum
			// The local cell has zero replicas; another cell holds the workload.
			client := fake.NewClientset(pdb)
			require.NoError(t, budgetdispatcher.Dispatch(t.Context(), dispatchKey(), informer, client.PolicyV1(), mapping, "local"))
			actual, err := client.PolicyV1().PodDisruptionBudgets("default").Get(t.Context(), "workload", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.expected, actual.Annotations[quota])
			require.Equal(t, "true", actual.Annotations[managed])
			require.Equal(t, "keep", actual.Annotations["other"])
			require.Equal(t, pdb.Spec, actual.Spec)
			require.Equal(t, pdb.Labels, actual.Labels)
			patch := client.Actions()[1].(kubetesting.PatchAction)
			require.Equal(t, types.MergePatchType, patch.GetPatchType())
			var body map[string]map[string]any
			require.NoError(t, json.Unmarshal(patch.GetPatch(), &body))
			require.Len(t, body, 1)
			require.Equal(t, "pdb-uid", body["metadata"]["uid"])
			require.Equal(t, "7", body["metadata"]["resourceVersion"])
		})
	}
}

func TestDispatchSkipsAndRepairs(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{
		"missing PPR", "unsupported", "other cell", "missing PDB", "scope mismatch",
		"equal", "unmanaged", "malformed", "negative minimum", "missing mapping",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ppr, pdb, informer := dispatchFixture()
			mapping := dispatchMapping()
			pdb.Annotations[managed], pdb.Annotations[quota] = "true", "5"
			client := fake.NewClientset(pdb)
			expectedActions, expectedError := 0, false
			switch scenario {
			case "missing PPR":
				informer.object = optional.None[*podseidonv1a1.PodProtector]()
			case "unsupported":
				mapping.ResolvePDB = func(*podseidonv1a1.PodProtector) (string, bool) { return "", false }
			case "other cell":
				ppr.Status.Cells = nil
			case "missing PDB":
				client = fake.NewClientset()
				expectedActions = 1
			case "scope mismatch":
				mapping.MatchesPDB = func(*podseidonv1a1.PodProtector, *policyv1.PodDisruptionBudget) bool { return false }
				expectedActions = 1
			case "equal":
				expectedActions = 1
			case "unmanaged", "malformed":
				if scenario == "unmanaged" {
					pdb.Annotations[managed] = "false"
				} else {
					pdb.Annotations[quota] = "05"
				}
				client = fake.NewClientset(pdb)
				expectedActions = 2
			case "negative minimum":
				ppr.Spec.MinAvailable = -1
				expectedError = true
			case "missing mapping":
				mapping.ResolvePDB = nil
				expectedError = true
			default:
				t.Fatalf("unknown scenario %q", scenario)
			}
			err := budgetdispatcher.Dispatch(t.Context(), dispatchKey(), informer, client.PolicyV1(), mapping, "local")
			if expectedError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, client.Actions(), expectedActions)
		})
	}
}

func TestDispatchRetry(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"informer", "get", "patch"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			_, pdb, informer := dispatchFixture()
			mapping := dispatchMapping()
			client := fake.NewClientset(pdb)
			conflict := apierrors.NewConflict(schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}, pdb.Name, nil)
			if operation == "informer" {
				informer.err = conflict
			} else {
				client.PrependReactor(operation, "poddisruptionbudgets",
					func(kubetesting.Action) (bool, runtime.Object, error) { return true, nil, conflict })
			}
			require.ErrorIs(t, budgetdispatcher.Dispatch(t.Context(), dispatchKey(), informer, client.PolicyV1(), mapping, "local"), conflict)
			if operation != "informer" {
				client.ReactionChain = client.ReactionChain[1:]
			}
			informer.err = nil
			require.NoError(t, budgetdispatcher.Dispatch(t.Context(), dispatchKey(), informer, client.PolicyV1(), mapping, "local"))
			actual, err := client.PolicyV1().PodDisruptionBudgets("default").Get(t.Context(), pdb.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "5", actual.Annotations[quota])
		})
	}
}

func dispatchKey() pprutil.PodProtectorKey {
	return pprutil.PodProtectorKey{SourceName: "core", NamespacedName: types.NamespacedName{Namespace: "default", Name: "ppr"}}
}

func dispatchFixture() (*podseidonv1a1.PodProtector, *policyv1.PodDisruptionBudget, snapshot) {
	ppr := &podseidonv1a1.PodProtector{
		Spec: podseidonv1a1.PodProtectorSpec{MinAvailable: 3},
		Status: podseidonv1a1.PodProtectorStatus{
			Summary: podseidonv1a1.PodProtectorStatusSummary{EstimatedAvailable: 8},
			Cells: []podseidonv1a1.PodProtectorCellStatus{
				{CellId: "local"}, {CellId: "remote", Aggregation: podseidonv1a1.PodProtectorAggregation{TotalReplicas: 8}},
			},
		},
	}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "workload", UID: "pdb-uid", ResourceVersion: "7",
		Labels: map[string]string{"name": "workload"}, Annotations: map[string]string{"other": "keep"},
	}, Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"name": "workload"}}}}
	return ppr, pdb, snapshot{IndexedInformer: nil, object: optional.Some(ppr), err: nil}
}

func dispatchMapping() budgetdispatcher.Mapping {
	return budgetdispatcher.Mapping{
		ResolvePDB: func(*podseidonv1a1.PodProtector) (string, bool) { return "workload", true },
		MatchesPDB: func(*podseidonv1a1.PodProtector, *policyv1.PodDisruptionBudget) bool { return true },
	}
}
