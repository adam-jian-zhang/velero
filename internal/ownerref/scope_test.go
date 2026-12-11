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

package ownerref

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1api "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestScopeValidationAndSourcePrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, scope       string
		baseline, invalid bool
	}{
		{"group", "- group: apps", true, false},
		{"kind", "- group: example.io\n  kind: Parent", false, false},
		{"empty", "- {}", false, true},
		{"malformed", "[", false, true},
		{"unknown field", "- group: apps\n  version: v1", false, true},
		{"pod denied", "- kind: Pod", false, true},
		{"pod baseline denied", "- kind: Pod", true, true},
		{"replica set denied", "- group: apps\n  kind: ReplicaSet", false, true},
		{"replica set baseline denied", "- group: apps\n  kind: ReplicaSet", true, true},
		{"replication controller denied", "- kind: ReplicationController", false, true},
		{"replication controller baseline denied", "- kind: ReplicationController", true, true},
		{"job baseline allowed", "- group: batch\n  kind: Job", true, false},
		{"job per-restore allowed", "- group: batch\n  kind: Job", false, false},
		{"namespace baseline allowed", "- kind: Namespace", true, false},
		{"namespace per-restore allowed", "- group: ''\n  kind: Namespace", false, false},
		{"pvc baseline allowed", "- kind: PersistentVolumeClaim", true, false},
		{"pvc delta", "- kind: PersistentVolumeClaim", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScope()
			err := s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{InScopeConfigKey: tc.scope}}, tc.baseline)
			if tc.invalid {
				require.Error(t, err)
				assert.Empty(t, s.entries)
			} else {
				require.NoError(t, err)
			}
			assert.False(t, s.IsInScope(schema.GroupVersionKind{Group: "apps", Kind: "ReplicaSet"}))
		})
	}
	s := NewScope()
	require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{InScopeConfigKey: "- group: example.io"}}, true))
	assert.True(t, s.IsInScope(schema.GroupVersionKind{Group: "example.io", Version: "v9", Kind: "Anything"}))
	for _, section := range []string{"specRefPaths", "quiesceOnRestore", "unknown"} {
		require.Error(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{section: "[]"}}, false))
	}
}

func TestScopeNamespaceUsesCommonSelection(t *testing.T) {
	namespace := schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}
	for _, baseline := range []bool{false, true} {
		t.Run(fmt.Sprintf("baseline=%t", baseline), func(t *testing.T) {
			s := NewScope()
			assert.False(t, s.IsInScope(namespace))
			assert.False(t, IsDeniedChildGroupKind(namespace.GroupKind()))
			require.Error(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{InScopeConfigKey: "- kind: Namespace\n- kind: Pod"}}, baseline))
			assert.Empty(t, s.entries, "failed validation must not add any inclusions")
			assert.False(t, s.IsInScope(namespace))
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{InScopeConfigKey: "- kind: Namespace"}}, baseline))
			assert.True(t, s.IsInScope(namespace))
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{OutOfScopeConfigKey: "- kind: Namespace"}}, false))
			assert.False(t, s.IsInScope(namespace), "per-restore exclusions win over either inclusion source")
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{InScopeConfigKey: "- kind: Namespace"}}, baseline))
			assert.False(t, s.IsInScope(namespace), "reapplying inclusions must not override exclusions")
			assert.False(t, IsDeniedGroupKind(namespace.GroupKind()), "Namespace must remain eligible as a PVC parent")
		})
	}
	for _, workload := range DenyListGroupKinds {
		assert.True(t, IsDeniedChildGroupKind(workload))
		assert.True(t, IsDeniedGroupKind(workload))
	}
}

func TestLoadScopeOptionalBaselineRequiredDelta(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1api.AddToScheme(scheme))
	baseline := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "velero-ownerref-config", Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: "- group: example.io"}}
	delta := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: "- kind: PersistentVolumeClaim"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline, delta).Build()
	ref := &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: delta.Name}
	s, warnings, err := LoadScope(context.Background(), c, "velero", baseline.Name, ref)
	require.NoError(t, err)
	assert.True(t, warnings.IsEmpty())
	assert.True(t, s.IsInScope(schema.GroupVersionKind{Group: "example.io", Kind: "Child"}))
	assert.True(t, s.IsInScope(schema.GroupVersionKind{Kind: "PersistentVolumeClaim"}))
	_, warnings, err = LoadScope(context.Background(), c, "velero", "absent", ref)
	require.NoError(t, err)
	assert.False(t, warnings.IsEmpty())
	ref.Name = "absent"
	_, _, err = LoadScope(context.Background(), c, "velero", baseline.Name, ref)
	require.Error(t, err)
	ref.Name = delta.Name
	baseline.Data[InScopeConfigKey] = "- kind: Pod"
	require.NoError(t, c.Update(context.Background(), baseline))
	_, _, err = LoadScope(context.Background(), c, "velero", baseline.Name, ref)
	require.ErrorContains(t, err, "baseline")
	ref.Kind = "Secret"
	_, _, err = LoadScope(context.Background(), c, "velero", baseline.Name, ref)
	require.ErrorContains(t, err, "reference")
}

func TestLoadScopeConfigurationActivation(t *testing.T) {
	for _, tc := range []struct {
		name, baselineName      string
		baseline, delta         map[string]string
		missingDelta            bool
		wantActive, wantWarning bool
		expected                string
	}{
		{name: "unconfigured"},
		{name: "explicit absent baseline", baselineName: "absent", wantWarning: true},
		{name: "explicit example baseline", baselineName: "velero-ownerref-config", baseline: map[string]string{InScopeConfigKey: "- group: example.io"}, wantActive: true},
		{name: "custom baseline only", baselineName: "custom", baseline: map[string]string{InScopeConfigKey: "- kind: Secret"}, wantActive: true},
		{name: "per-restore only", delta: map[string]string{InScopeConfigKey: "- kind: PersistentVolumeClaim"}, wantActive: true},
		{name: "combined", baseline: map[string]string{InScopeConfigKey: "- group: example.io"}, delta: map[string]string{InScopeConfigKey: "- kind: PersistentVolumeClaim"}, wantActive: true},
		{name: "empty baseline", baseline: map[string]string{}},
		{name: "empty restore", delta: map[string]string{InScopeConfigKey: "[]"}},
		{name: "empty both", baseline: map[string]string{}, delta: map[string]string{}},
		{name: "exclusions only", delta: map[string]string{OutOfScopeConfigKey: "- group: example.io"}},
		{name: "exact inclusion excluded", baseline: map[string]string{InScopeConfigKey: "- kind: PersistentVolumeClaim"}, delta: map[string]string{OutOfScopeConfigKey: "- kind: PersistentVolumeClaim"}},
		{name: "group inclusion excluded", baseline: map[string]string{InScopeConfigKey: "- group: example.io"}, delta: map[string]string{OutOfScopeConfigKey: "- group: example.io"}},
		{name: "group exclusion overrides exact", delta: map[string]string{InScopeConfigKey: "- group: example.io\n  kind: Child", OutOfScopeConfigKey: "- group: example.io"}},
		{name: "all combined inclusions excluded", baseline: map[string]string{InScopeConfigKey: "- group: example.io"}, delta: map[string]string{InScopeConfigKey: "- kind: PersistentVolumeClaim", OutOfScopeConfigKey: "- group: example.io\n- kind: PersistentVolumeClaim"}},
		{name: "partial group exclusion", baseline: map[string]string{InScopeConfigKey: "- group: example.io"}, delta: map[string]string{OutOfScopeConfigKey: "- group: example.io\n  kind: Child"}, wantActive: true},
		{name: "restore survives excluded baseline", baseline: map[string]string{InScopeConfigKey: "- group: example.io"}, delta: map[string]string{InScopeConfigKey: "- kind: Secret", OutOfScopeConfigKey: "- group: example.io"}, wantActive: true},
		{name: "Namespace baseline selected", baseline: map[string]string{InScopeConfigKey: "- kind: Namespace"}, wantActive: true},
		{name: "Namespace baseline excluded", baseline: map[string]string{InScopeConfigKey: "- kind: Namespace"}, delta: map[string]string{OutOfScopeConfigKey: "- kind: Namespace"}},
		{name: "Namespace selected", delta: map[string]string{InScopeConfigKey: "- kind: Namespace"}, wantActive: true},
		{name: "Namespace excluded", delta: map[string]string{InScopeConfigKey: "- kind: Namespace", OutOfScopeConfigKey: "- kind: Namespace"}},
		{name: "Job baseline selected", baseline: map[string]string{InScopeConfigKey: "- group: batch\n  kind: Job"}, wantActive: true},
		{name: "Job restore selected", delta: map[string]string{InScopeConfigKey: "- group: batch\n  kind: Job"}, wantActive: true},
		{name: "Job excluded", baseline: map[string]string{InScopeConfigKey: "- group: batch\n  kind: Job"}, delta: map[string]string{OutOfScopeConfigKey: "- group: batch\n  kind: Job"}},
		{name: "Job group excluded", delta: map[string]string{InScopeConfigKey: "- group: batch\n  kind: Job", OutOfScopeConfigKey: "- group: batch"}},
		{name: "missing restore", missingDelta: true, expected: "load ownerRefConfigMap"},
		{name: "invalid baseline despite exclusions", baseline: map[string]string{InScopeConfigKey: "- kind: Pod"}, delta: map[string]string{OutOfScopeConfigKey: "- kind: Pod"}, expected: "invalid baseline"},
		{name: "invalid restore despite empty baseline", baseline: map[string]string{}, delta: map[string]string{InScopeConfigKey: "["}, expected: "invalid ownerRefConfigMap"},
		{name: "denied inclusion despite exclusions", delta: map[string]string{InScopeConfigKey: "- kind: Pod", OutOfScopeConfigKey: "- kind: Pod"}, expected: "child deny list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1api.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			baselineName := tc.baselineName
			if tc.baseline != nil && baselineName == "" {
				baselineName = "baseline"
			}
			if baselineName != "velero-ownerref-config" {
				// An unselected ConfigMap must never contribute inclusions, even when a named baseline is absent.
				require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "velero-ownerref-config", Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: "- group: decoy.io"}}))
			}
			if tc.baseline != nil {
				require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: baselineName, Namespace: "velero"}, Data: tc.baseline}))
			}
			if tc.delta != nil {
				require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "velero"}, Data: tc.delta}))
			}
			var ref *corev1api.TypedLocalObjectReference
			if tc.delta != nil || tc.missingDelta {
				ref = &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: "delta"}
			}
			scope, warnings, err := LoadScope(t.Context(), c, "velero", baselineName, ref)
			if tc.expected != "" {
				require.ErrorContains(t, err, tc.expected)
				assert.Nil(t, scope)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantWarning, !warnings.IsEmpty())
			assert.Equal(t, tc.wantActive, scope != nil)
			if tc.baselineName != "" {
				assert.False(t, scope.IsInScope(schema.GroupVersionKind{Group: "decoy.io", Kind: "Child"}))
			}
		})
	}
}

func TestLoadScopeReadsOnlySelectedConfigMaps(t *testing.T) {
	for _, data := range []string{"- group: unselected.io", "["} {
		for _, deltaPresent := range []bool{false, true} {
			t.Run(data+"/delta="+strconv.FormatBool(deltaPresent), func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, corev1api.AddToScheme(scheme))
				var reads []client.ObjectKey
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
					&corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "velero-ownerref-config", Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: data}},
					&corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: "- kind: Secret"}},
				).WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						reads = append(reads, key)
						return base.Get(ctx, key, obj, opts...)
					},
				}).Build()
				var ref *corev1api.TypedLocalObjectReference
				if deltaPresent {
					ref = &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: "delta"}
				}
				scope, warnings, err := LoadScope(t.Context(), c, "velero", "", ref)
				require.NoError(t, err)
				assert.True(t, warnings.IsEmpty(), "%+v", warnings)
				if deltaPresent {
					assert.Equal(t, []client.ObjectKey{{Namespace: "velero", Name: "delta"}}, reads)
					require.NotNil(t, scope)
					assert.True(t, scope.IsInScope(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}))
					assert.False(t, scope.IsInScope(schema.GroupVersionKind{Group: "unselected.io", Kind: "Child"}))
				} else {
					assert.Empty(t, reads, "no configuration references must mean no ConfigMap reads")
					assert.Nil(t, scope)
				}
			})
		}
	}
}

func TestLoadScopeBaselineReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "baseline", errors.New("denied"))},
		{"unavailable", apierrors.NewServiceUnavailable("unavailable")},
	} {
		for _, baselineName := range []string{"baseline", "custom"} {
			for _, deltaPresent := range []bool{false, true} {
				t.Run(tc.name+"/"+baselineName+"/delta="+strconv.FormatBool(deltaPresent), func(t *testing.T) {
					scheme := runtime.NewScheme()
					require.NoError(t, corev1api.AddToScheme(scheme))
					c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key.Name != "delta" {
								return tc.err
							}
							return base.Get(ctx, key, obj, opts...)
						},
					}).Build()
					var ref *corev1api.TypedLocalObjectReference
					if deltaPresent {
						require.NoError(t, c.Create(t.Context(), &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: "- kind: Secret"}}))
						ref = &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: "delta"}
					}
					scope, warnings, err := LoadScope(t.Context(), c, "velero", baselineName, ref)
					require.NoError(t, err)
					assert.False(t, warnings.IsEmpty())
					assert.Equal(t, deltaPresent, scope != nil)
				})
			}
		}
	}
}

func TestScopeExclusionPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, baseline, included, excluded string
		gvk                                schema.GroupVersionKind
		want                               bool
	}{
		{"kind overrides baseline group", "- group: example.io", "", "- group: example.io\n  kind: Child", schema.GroupVersionKind{Group: "example.io", Version: "v2", Kind: "Child"}, false},
		{"kind overrides baseline kind", "- group: example.io\n  kind: Child", "", "- group: example.io\n  kind: Child", schema.GroupVersionKind{Group: "example.io", Kind: "Child"}, false},
		{"kind overrides restore group", "", "- group: example.io", "- group: example.io\n  kind: Child", schema.GroupVersionKind{Group: "example.io", Kind: "Child"}, false},
		{"group overrides both exact inclusions", "- group: example.io\n  kind: Child", "- group: example.io\n  kind: Child", "- group: example.io", schema.GroupVersionKind{Group: "example.io", Version: "v9", Kind: "Child"}, false},
		{"unexcluded sibling", "- group: example.io", "", "- group: example.io\n  kind: Child", schema.GroupVersionKind{Group: "example.io", Kind: "Sibling"}, true},
		{"unexcluded group", "- group: another.io", "", "- group: example.io", schema.GroupVersionKind{Group: "another.io", Kind: "Child"}, true},
		{"PVC exclusion overrides restore inclusion", "", "- kind: PersistentVolumeClaim", "- kind: PersistentVolumeClaim", schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, false},
		{"PVC baseline selected", "- kind: PersistentVolumeClaim", "", "", schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, true},
		{"PVC baseline excluded", "- kind: PersistentVolumeClaim", "", "- kind: PersistentVolumeClaim", schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, false},
		{"PVC default excluded", "", "", "", schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, false},
		{"PVC restore selected", "", "- kind: PersistentVolumeClaim", "", schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}, true},
		{"Job default excluded", "", "", "", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, false},
		{"Job baseline selected", "- group: batch\n  kind: Job", "", "", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, true},
		{"Job restore selected", "", "- group: batch\n  kind: Job", "", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, true},
		{"Job baseline group selected", "- group: batch", "", "", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, true},
		{"Job restore group selected", "", "- group: batch", "", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, true},
		{"Job exclusion overrides baseline group", "- group: batch", "", "- group: batch\n  kind: Job", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, false},
		{"Job exclusion overrides restore inclusion", "", "- group: batch\n  kind: Job", "- group: batch\n  kind: Job", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, false},
		{"batch exclusion overrides Job baseline", "- group: batch\n  kind: Job", "", "- group: batch", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, false},
		{"batch exclusion overrides Job restore", "", "- group: batch\n  kind: Job", "- group: batch", schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, false},
		{"denied exclusion allowed", "- group: apps", "", "- group: apps\n  kind: ReplicaSet", schema.GroupVersionKind{Group: "apps", Kind: "ReplicaSet"}, false},
		{"deny list still wins", "- group: apps", "", "[]", schema.GroupVersionKind{Group: "apps", Kind: "ReplicaSet"}, false},
		{"empty list preserves baseline", "- group: example.io", "", "[]", schema.GroupVersionKind{Group: "example.io", Kind: "Child"}, true},
		{"empty value preserves baseline", "- group: example.io", "", "", schema.GroupVersionKind{Group: "example.io", Kind: "Child"}, true},
		{"exclusion does not include", "", "", "- group: other.io", schema.GroupVersionKind{Group: "example.io", Kind: "Child"}, false},
		{"duplicate exclusions", "- group: example.io", "", "- group: example.io\n- group: example.io", schema.GroupVersionKind{Group: "example.io", Kind: "Child"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScope()
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{InScopeConfigKey: tc.baseline}}, true))
			data := map[string]string{OutOfScopeConfigKey: tc.excluded}
			if tc.included != "" {
				data[InScopeConfigKey] = tc.included
			}
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: data}, false))
			assert.Equal(t, tc.want, s.IsInScope(tc.gvk))
			// Reapplying a configuration is harmless and cannot restore excluded kinds.
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: data}, false))
			assert.Equal(t, tc.want, s.IsInScope(tc.gvk))
		})
	}
}

func TestScopeExclusionValidationIsAtomic(t *testing.T) {
	for _, tc := range []struct {
		name      string
		data      map[string]string
		baseline  bool
		wantError string
	}{
		{"baseline exclusions", map[string]string{OutOfScopeConfigKey: "- group: example.io"}, true, "server baseline"},
		{"baseline empty list", map[string]string{OutOfScopeConfigKey: "[]"}, true, "server baseline"},
		{"baseline empty value", map[string]string{OutOfScopeConfigKey: ""}, true, "server baseline"},
		{"malformed exclusions", map[string]string{InScopeConfigKey: "- group: added.io", OutOfScopeConfigKey: "["}, false, "outOfScope"},
		{"unknown field", map[string]string{OutOfScopeConfigKey: "- group: example.io\n  version: v1"}, false, "outOfScope"},
		{"empty entry after valid entry", map[string]string{InScopeConfigKey: "- group: added.io", OutOfScopeConfigKey: "- group: example.io\n- {}"}, false, "outOfScope"},
		{"core group needs kind", map[string]string{OutOfScopeConfigKey: "- group: ''"}, false, "outOfScope"},
		{"mapping instead of list", map[string]string{OutOfScopeConfigKey: "group: example.io"}, false, "outOfScope"},
		{"invalid inclusion with valid exclusions", map[string]string{InScopeConfigKey: "[", OutOfScopeConfigKey: "- group: example.io"}, false, "inScope"},
		{"exclusion cannot hide denied inclusion", map[string]string{InScopeConfigKey: "- kind: Pod", OutOfScopeConfigKey: "- kind: Pod"}, false, "deny list"},
		{"unknown section", map[string]string{OutOfScopeConfigKey: "- group: example.io", "deScope": "[]"}, false, "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScope()
			require.NoError(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: map[string]string{
				InScopeConfigKey: "- group: example.io", OutOfScopeConfigKey: "- group: example.io\n  kind: ExistingExclusion",
			}}, false))
			beforeIncluded, beforeExcluded := maps.Clone(s.entries), maps.Clone(s.excludedEntries)
			require.ErrorContains(t, s.MergeConfigMap(&corev1api.ConfigMap{Data: tc.data}, tc.baseline), tc.wantError)
			assert.Equal(t, beforeIncluded, s.entries)
			assert.Equal(t, beforeExcluded, s.excludedEntries)
		})
	}
}

func TestLoadScopeExclusionOnlyConfigMap(t *testing.T) {
	for _, baselineName := range []string{"velero-ownerref-config", "custom-baseline"} {
		t.Run(baselineName, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1api.AddToScheme(scheme))
			baseline := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: baselineName, Namespace: "velero"}, Data: map[string]string{InScopeConfigKey: "- group: example.io"}}
			delta := &corev1api.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "velero"}, Data: map[string]string{OutOfScopeConfigKey: "- group: example.io\n  kind: Child"}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline, delta).Build()
			ref := &corev1api.TypedLocalObjectReference{Kind: "ConfigMap", Name: delta.Name}
			s, warnings, err := LoadScope(t.Context(), c, "velero", baselineName, ref)
			require.NoError(t, err)
			assert.True(t, warnings.IsEmpty())
			assert.False(t, s.IsInScope(schema.GroupVersionKind{Group: "example.io", Kind: "Child"}))
			assert.True(t, s.IsInScope(schema.GroupVersionKind{Group: "example.io", Kind: "Sibling"}))
			// Per-restore exclusions cannot hide invalid baseline inclusions.
			baseline.Data[InScopeConfigKey] = "- kind: Pod"
			require.NoError(t, c.Update(t.Context(), baseline))
			delta.Data[OutOfScopeConfigKey] = "- kind: Pod"
			require.NoError(t, c.Update(t.Context(), delta))
			_, _, err = LoadScope(t.Context(), c, "velero", baselineName, ref)
			require.ErrorContains(t, err, "baseline")
		})
	}
}

func TestRegistryCompletionAndConcurrentRegistration(t *testing.T) {
	s := NewState(NewScope())
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			uid := types.UID(strconv.Itoa(i))
			s.Register(uid, UIDMappingRecord{LiveUID: uid, Name: "parent"})
			s.Enqueue(OwnerPatchRequest{Name: string(uid)})
		})
	}
	wg.Wait()
	records, queue := s.Complete()
	require.Len(t, records, 100)
	require.Len(t, queue, 100)
	s.Register("late", UIDMappingRecord{LiveUID: "later"})
	s.Enqueue(OwnerPatchRequest{Name: "late"})
	delete(records, "0")
	records, queue = s.Complete()
	assert.Empty(t, records)
	assert.Empty(t, queue)
}
