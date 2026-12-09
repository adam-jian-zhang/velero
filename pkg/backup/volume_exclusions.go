/*
Copyright The Velero Contributors.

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
package backup

import (
	"context"
	"fmt"

	"github.com/sirupsen/logrus"
	corev1api "k8s.io/api/core/v1"
	kbclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/velero-io/velero/internal/resourcepolicies"
	"github.com/velero-io/velero/pkg/util/kube"
)

func (ib *itemBackupper) policyVolumeForPVC(pvc *corev1api.PersistentVolumeClaim) (resourcepolicies.VolumeFilterData, error) {
	pv, err := kube.GetPVForVolumePolicy(pvc, ib.kbClient)
	return resourcepolicies.NewVolumeFilterData(pv, nil, pvc), err
}

func (ib *itemBackupper) policyVolumeForPV(pv *corev1api.PersistentVolume) (resourcepolicies.VolumeFilterData, error) {
	var pvc *corev1api.PersistentVolumeClaim
	if pv.Spec.ClaimRef != nil {
		pvc = new(corev1api.PersistentVolumeClaim)
		if err := ib.kbClient.Get(context.Background(), kbclient.ObjectKey{Namespace: pv.Spec.ClaimRef.Namespace, Name: pv.Spec.ClaimRef.Name}, pvc); err != nil {
			return resourcepolicies.VolumeFilterData{}, fmt.Errorf("resolve PVC for PV %s: %w", pv.Name, err)
		}
	}
	return resourcepolicies.NewVolumeFilterData(pv, nil, pvc), nil
}

func (ib *itemBackupper) warnDroppedAction(identity, action string, log logrus.FieldLogger) {
	if _, seen := ib.backupRequest.exclusionWarnings.LoadOrStore([2]string{identity, action}, struct{}{}); seen {
		return
	}
	log.Warnf("Volume policy exclusions from global baseline were dropped for %s: selected action %q cannot filter source data", identity, action)
}
