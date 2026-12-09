/*
Copyright the Velero contributors.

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

package volumehelper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1api "k8s.io/api/core/v1"
)

func TestIsPodVolumeDataSource(t *testing.T) {
	tests := []struct {
		name   string
		volume corev1api.Volume
		want   bool
	}{
		{"PVC", corev1api.Volume{Name: "data", VolumeSource: corev1api.VolumeSource{PersistentVolumeClaim: &corev1api.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}, true},
		{"emptyDir", corev1api.Volume{Name: "scratch", VolumeSource: corev1api.VolumeSource{EmptyDir: &corev1api.EmptyDirVolumeSource{}}}, true},
		{"hostPath", corev1api.Volume{Name: "h", VolumeSource: corev1api.VolumeSource{HostPath: &corev1api.HostPathVolumeSource{Path: "/x"}}}, false},
		{"secret", corev1api.Volume{Name: "s", VolumeSource: corev1api.VolumeSource{Secret: &corev1api.SecretVolumeSource{SecretName: "s"}}}, false},
		{"configMap", corev1api.Volume{Name: "c", VolumeSource: corev1api.VolumeSource{ConfigMap: &corev1api.ConfigMapVolumeSource{}}}, false},
		{"projected", corev1api.Volume{Name: "kube-api-access-x", VolumeSource: corev1api.VolumeSource{Projected: &corev1api.ProjectedVolumeSource{}}}, false},
		{"downwardAPI", corev1api.Volume{Name: "d", VolumeSource: corev1api.VolumeSource{DownwardAPI: &corev1api.DownwardAPIVolumeSource{}}}, false},
		{"default token", corev1api.Volume{Name: "default-token-abc"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsPodVolumeDataSource(tt.volume))
		})
	}
}
