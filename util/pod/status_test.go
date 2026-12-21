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

package podutil_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"

	podutil "github.com/kubewharf/podseidon/util/pod"
)

func TestGetPodStatusPendingAndUnscheduled(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}
	getStatus := func() podutil.PodStatus {
		return podutil.GetPodStatus(clock.RealClock{}, pod, 0, nil)
	}

	status := getStatus()
	assert.True(t, status.IsPending)
	assert.False(t, status.IsScheduled)
	assert.False(t, status.IsUnscheduled)

	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse}}
	status = getStatus()
	assert.True(t, status.IsPending)
	assert.True(t, status.IsUnscheduled)

	pod.Status.Conditions[0].Status = corev1.ConditionUnknown
	status = getStatus()
	assert.False(t, status.IsScheduled)
	assert.False(t, status.IsUnscheduled)

	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	pod.Spec.NodeName = "worker-1"
	status = getStatus()
	assert.True(t, status.IsPending)
	assert.False(t, status.IsUnscheduled)

	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	pod.Status.Phase = corev1.PodRunning
	status = getStatus()
	assert.False(t, status.IsPending)
	assert.True(t, status.IsScheduled)
	assert.False(t, status.IsUnscheduled)
}
