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
	"strconv"

	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	policyv1client "k8s.io/client-go/kubernetes/typed/policy/v1"

	podseidonv1a1 "github.com/kubewharf/podseidon/apis/v1alpha1"

	"github.com/kubewharf/podseidon/util/errors"
	pprutil "github.com/kubewharf/podseidon/util/podprotector"
)

const (
	managedAnnotation = "podseidon.kubewharf.io/managed"
	quotaAnnotation   = "podseidon.kubewharf.io/fed-disruption-allowed"
)

// Mapping identifies the member PDB corresponding to a supported workload.
type Mapping struct {
	// ResolvePDB returns the member PDB name; false skips unsupported PPRs.
	ResolvePDB func(*podseidonv1a1.PodProtector) (string, bool)
	// MatchesPDB checks the actual PDB's ownership and protection scope.
	MatchesPDB func(*podseidonv1a1.PodProtector, *policyv1.PodDisruptionBudget) bool
}

// Dispatch reads the latest PPR and actual PDB after each aggregator reconcile.
// It keeps no publication state: equal annotations skip PATCH; failures return
// to the existing worker for retry. Missing objects require no publication.
func Dispatch(
	ctx context.Context, key pprutil.PodProtectorKey, informer pprutil.IndexedInformer,
	client policyv1client.PolicyV1Interface, mapping Mapping, cellID string,
) error {
	if mapping.ResolvePDB == nil || mapping.MatchesPDB == nil {
		return errors.TagErrorf("InvalidBudgetMapping", "budget publication requires PDB mapping callbacks")
	}
	object, err := informer.Get(key)
	if err != nil {
		return errors.TagWrapf("BudgetGetPPR", err, "read latest PPR")
	}
	ppr, exists := object.Get()
	if !exists {
		return nil
	}
	name, supported := mapping.ResolvePDB(ppr)
	if !supported || !hasCell(ppr, cellID) {
		return nil
	}
	if ppr.Spec.MinAvailable < 0 {
		return errors.TagErrorf("InvalidBudgetInput", "negative minAvailable")
	}
	// Every member gets the full global surplus, even when its local total is
	// zero. Godel caps native allowance by this value; webhook checks admission.
	var budget int32
	if ppr.Status.Summary.EstimatedAvailable > ppr.Spec.MinAvailable {
		budget = ppr.Status.Summary.EstimatedAvailable - ppr.Spec.MinAvailable
	}
	pdbs := client.PodDisruptionBudgets(key.Namespace)
	pdb, err := pdbs.Get(ctx, name, metav1.GetOptions{})
	if isMissingPDB(err, name) {
		// Octagram may deliberately omit the PDB for small workloads.
		return nil
	}
	if err != nil {
		return errors.TagWrapf("BudgetGetPDB", err, "get member PDB")
	}
	if !mapping.MatchesPDB(ppr, pdb) {
		return nil
	}
	value := strconv.FormatInt(int64(budget), 10)
	if pdb.Annotations[managedAnnotation] == "true" && pdb.Annotations[quotaAnnotation] == value {
		return nil
	}
	// Merge only the two consumed annotations, preserving other metadata.
	// RV guards concurrent updates; UID prevents applying to a recreated PDB.
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": pdb.UID, "resourceVersion": pdb.ResourceVersion,
		"annotations": map[string]string{managedAnnotation: "true", quotaAnnotation: value},
	}})
	if err != nil {
		return errors.TagWrapf("BudgetPatchEncode", err, "encode member budget patch")
	}
	_, err = pdbs.Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	if err != nil {
		return errors.TagWrapf("BudgetPatchPDB", err, "patch member budget")
	}
	return nil
}

// isMissingPDB distinguishes a deliberately absent object from an unavailable
// API endpoint. Treating both 404s as missing would silently disable publication.
func isMissingPDB(err error, name string) bool {
	var status apierrors.APIStatus
	return apierrors.IsNotFound(err) && stderrors.As(err, &status) &&
		status.Status().Details != nil && status.Status().Details.Name == name &&
		status.Status().Details.Kind == "poddisruptionbudgets"
}

// hasCell restricts publication to PPRs associated with this member.
func hasCell(ppr *podseidonv1a1.PodProtector, cellID string) bool {
	for _, cell := range ppr.Status.Cells {
		if cell.CellId == cellID {
			return true
		}
	}
	return false
}
