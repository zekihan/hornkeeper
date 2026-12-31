package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1 "k8s.io/api/core/v1"
	kerror "k8s.io/apimachinery/pkg/api/errors"
	kschema "k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/zekihan/hornkeeper/internal/config"
)

type fixture struct {
	r       *Reconciler
	c       client.WithWatch
	pvc     *corev1.PersistentVolumeClaim
	pv      *corev1.PersistentVolume
	volume  *unstructured.Unstructured
	patches int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.BackupTarget = "rustfs"
	cfg.Replicas = 2
	f := &fixture{r: &Reconciler{Config: cfg, Metrics: NewMetrics(prometheus.NewRegistry())}}
	f.pvc = &corev1.PersistentVolumeClaim{
		Name:      "claim",
		Namespace: "app",
		UID:       "claim-uid",
		Labels:    map[string]string{EnabledLabel: "true"},
		Spec:      corev1.PersistentVolumeClaimSpec{VolumeName: "pv"},
		Status:    corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	f.pv = &corev1.PersistentVolume{
		Name: "pv",
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{
				Namespace: "app",
				Name:      "claim",
				UID:       "claim-uid",
			},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       LonghornDriver,
					VolumeHandle: "restored-volume",
				},
			},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	f.volume = Resource(VolumeGVK)
	f.volume.SetName("restored-volume")
	f.volume.SetNamespace("longhorn")
	f.volume.SetUID("volume-uid")
	f.volume.SetLabels(map[string]string{"keep": "this"})
	f.volume.Object["spec"] = map[string]any{
		"backupTargetName": "default",
		"numberOfReplicas": int64(1),
		"dataLocality":     "disabled",
		"size":             "1073741824",
		"nodeID":           "node-a",
		"fromBackup":       "s3://old-backup",
		"encrypted":        true,
	}
	f.volume.Object["status"] = map[string]any{"state": "attached", "robustness": "healthy"}
	defaultTarget, rustfsTarget := Resource(BackupTargetGVK), Resource(BackupTargetGVK)
	defaultTarget.SetName("default")
	defaultTarget.SetNamespace("longhorn")
	rustfsTarget.SetName("rustfs")
	rustfsTarget.SetNamespace("longhorn")
	f.c = fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(f.pvc, f.pv, f.volume, defaultTarget, rustfsTarget).
		WithStatusSubresource(f.pvc, f.pv).
		WithIndex(&corev1.PersistentVolumeClaim{}, claimVolumeIndex, ClaimVolumeIndex).
		WithIndex(&corev1.PersistentVolume{}, volumeHandleIndex, VolumeHandleIndex).
		WithIndex(&corev1.PersistentVolumeClaim{}, claimBackupTargetIndex, f.r.ClaimBackupTargetIndex).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			f.patches++
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var body map[string]any
			if err := json.Unmarshal(data, &body); err != nil {
				return err
			}
			spec, ok := body["spec"].(map[string]any)
			if !ok || len(spec) != 1 {
				t.Fatalf("patch must own exactly one field: %s", data)
			}
			for key := range spec {
				if !slices.ContainsFunc(
					volumeFields,
					func(f volumeField) bool { return f.name == key },
				) {
					t.Fatalf("unowned field %q", key)
				}
			}
			metadata, ok := body["metadata"].(map[string]any)
			if !ok || metadata["resourceVersion"] == nil || len(metadata) != 1 {
				t.Fatalf("missing optimistic lock or unrelated metadata: %s", data)
			}
			if len(body) != 2 {
				t.Fatalf("unexpected patch content: %s", data)
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}).
		Build()
	f.r.Client = f.c
	f.r.Reader = f.c
	return f
}

func (f *fixture) reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	result, err := f.r.Reconcile(
		t.Context(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
	)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// splitMetadata places the opt-in key in labels and every setting in annotations.
func splitMetadata(keys map[string]string) (map[string]string, map[string]string) {
	var labels, annotations map[string]string

	for k, v := range keys {
		if k == EnabledLabel {
			labels = map[string]string{k: v}
			continue
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[k] = v
	}
	return labels, annotations
}

func (f *fixture) metadata(t *testing.T, keys map[string]string) {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(f.pvc), pvc); err != nil {
		t.Fatal(err)
	}
	pvc.Labels, pvc.Annotations = splitMetadata(keys)
	if err := f.c.Update(t.Context(), pvc); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) getVolume(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	v := Resource(VolumeGVK)
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(f.volume), v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (f *fixture) settings(t *testing.T, target string, replicas int64) {
	t.Helper()
	v := f.getVolume(t)
	actualTarget, _, err := unstructured.NestedString(v.Object, "spec", "backupTargetName")
	if err != nil {
		t.Fatal(err)
	}
	actualReplicas, _, err := unstructured.NestedInt64(v.Object, "spec", "numberOfReplicas")
	if err != nil {
		t.Fatal(err)
	}
	if actualTarget != target || actualReplicas != replicas {
		t.Fatalf(
			"got target=%q replicas=%d, want %q %d",
			actualTarget,
			actualReplicas,
			target,
			replicas,
		)
	}
}

func TestOptIn(t *testing.T) {
	for _, value := range []string{"", "false", "TRUE", "True", "1", "yes", " true", "enabled"} {
		t.Run(value, func(t *testing.T) {
			f := newFixture(t)
			labels := map[string]string{BackupTargetAnnotation: "rustfs", ReplicasAnnotation: "2"}
			if value != "" {
				labels[EnabledLabel] = value
			}
			f.metadata(t, labels)
			f.r.Reader = interceptor.NewClient(
				f.c,
				interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.PersistentVolumeClaim); !ok {
							t.Fatal("disabled claim must not read PV or Longhorn objects")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				},
			)
			var logs bytes.Buffer
			ctx := ctrl.LoggerInto(
				t.Context(),
				logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil)),
			)
			result, err := f.r.Reconcile(
				ctx,
				ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
			)
			if err != nil {
				t.Fatal(err)
			}
			if result.RequeueAfter != 0 {
				t.Fatal("disabled PVC was requeued")
			}
			f.settings(t, "default", 1)
			if f.patches != 0 {
				t.Fatal("disabled PVC was patched")
			}
			wantWarning := value != "" && value != "false"
			if gotWarning := strings.Contains(
				logs.String(),
				`"level":"WARN"`,
			); gotWarning != wantWarning {
				t.Fatalf("warning logged = %t, want %t: %s", gotWarning, wantWarning, logs.String())
			}
		})
	}
}

func TestSettingsAsLabelsAreIgnored(t *testing.T) {
	f := newFixture(t)
	pvc := &corev1.PersistentVolumeClaim{}
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(f.pvc), pvc); err != nil {
		t.Fatal(err)
	}
	pvc.Labels = map[string]string{
		EnabledLabel:               "true",
		BackupTargetAnnotation:     "default",
		ReplicasAnnotation:         "3",
		SnapshotMaxCountAnnotation: "100",
	}
	if err := f.c.Update(t.Context(), pvc); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.settings(t, "rustfs", 2)
	if got := f.specField(t, "snapshotMaxCount"); got != nil {
		t.Fatalf("label-only optional field was set: %v", got)
	}
}

func TestDefaultsOverridesRemovalDisablingAndDrift(t *testing.T) {
	f := newFixture(t)
	before := f.getVolume(t).DeepCopy()
	if result := f.reconcile(t); result.RequeueAfter != f.r.Config.ResyncInterval {
		t.Fatal("missing periodic retry")
	}
	f.settings(t, "rustfs", 2)
	patched := f.patches
	f.reconcile(t)
	if f.patches != patched {
		t.Fatal("no-op reconcile wrote a patch")
	}
	f.metadata(
		t,
		map[string]string{
			EnabledLabel:           "true",
			BackupTargetAnnotation: "default",
			ReplicasAnnotation:     "3",
		},
	)
	f.reconcile(t)
	f.settings(t, "default", 3)
	f.metadata(t, map[string]string{EnabledLabel: "true", ReplicasAnnotation: "3"})
	f.reconcile(t)
	f.settings(t, "rustfs", 3)
	f.metadata(t, map[string]string{EnabledLabel: "true"})
	f.reconcile(t)
	f.settings(t, "rustfs", 2)
	v := f.getVolume(t)
	_ = unstructured.SetNestedField(v.Object, int64(4), "spec", "numberOfReplicas")
	_ = unstructured.SetNestedField(v.Object, "default", "spec", "backupTargetName")
	if err := f.c.Update(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	// A fresh Reconciler has no previous-process state but still corrects drift.
	reconcilerCopy := *f.r
	f.r = &reconcilerCopy
	f.reconcile(t)
	f.settings(t, "rustfs", 2)
	for _, labels := range []map[string]string{{EnabledLabel: "false", ReplicasAnnotation: "5"}, {ReplicasAnnotation: "5"}} {
		f.metadata(t, labels)
		f.reconcile(t)
		f.settings(t, "rustfs", 2)
	}
	after := f.getVolume(t)
	for _, obj := range []*unstructured.Unstructured{before, after} {
		unstructured.RemoveNestedField(obj.Object, "spec", "backupTargetName")
		unstructured.RemoveNestedField(obj.Object, "spec", "numberOfReplicas")
		obj.SetResourceVersion("")
	}
	if !reflect.DeepEqual(before.Object, after.Object) {
		t.Fatalf("unrelated fields changed: before=%v after=%v", before.Object, after.Object)
	}
}

func TestInvalidFieldsAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		name             string
		labels           map[string]string
		locality, layout string
		target           string
		replicas         int64
	}{
		{"empty replica", map[string]string{ReplicasAnnotation: ""}, "", "", "rustfs", 1},
		{"zero replica", map[string]string{ReplicasAnnotation: "0"}, "", "", "rustfs", 1},
		{"negative replica", map[string]string{ReplicasAnnotation: "-1"}, "", "", "rustfs", 1},
		{"large replica", map[string]string{ReplicasAnnotation: "21"}, "", "", "rustfs", 1},
		{"overflow replica", map[string]string{ReplicasAnnotation: "999999999999999999999999"}, "", "", "rustfs", 1},
		{"decimal replica", map[string]string{ReplicasAnnotation: "2.0"}, "", "", "rustfs", 1},
		{"signed replica", map[string]string{ReplicasAnnotation: "+2"}, "", "", "rustfs", 1},
		{"whitespace replica", map[string]string{ReplicasAnnotation: " 2"}, "", "", "rustfs", 1},
		{"empty target", map[string]string{BackupTargetAnnotation: ""}, "", "", "default", 2},
		{"bad target", map[string]string{BackupTargetAnnotation: "BAD_target"}, "", "", "default", 2},
		{"missing target", map[string]string{BackupTargetAnnotation: "missing"}, "", "", "default", 2},
		{"both invalid", map[string]string{BackupTargetAnnotation: "missing", ReplicasAnnotation: "nope"}, "", "", "default", 1},
		{"strict local default", nil, "strict-local", "", "rustfs", 1},
		{"strict local override", map[string]string{ReplicasAnnotation: "3"}, "strict-local", "", "rustfs", 1},
		{"strict local valid", map[string]string{ReplicasAnnotation: "1"}, "strict-local", "", "rustfs", 1},
		{"sharded", nil, "disabled", "sharded", "rustfs", 1},
		{"max replicas", map[string]string{ReplicasAnnotation: "20"}, "", "", "rustfs", 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			labels := map[string]string{EnabledLabel: "true"}
			maps.Copy(labels, tc.labels)
			f.metadata(t, labels)
			v := f.getVolume(t)
			if tc.locality != "" {
				_ = unstructured.SetNestedField(v.Object, tc.locality, "spec", "dataLocality")
			}
			if tc.layout != "" {
				_ = unstructured.SetNestedField(v.Object, tc.layout, "spec", "dataLayout", "type")
			}
			if err := f.c.Update(t.Context(), v); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			f.settings(t, tc.target, tc.replicas)
		})
	}
}

func TestBindingAndVolumeResolution(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*fixture)
		allowed bool
	}{
		{"restored handle", func(*fixture) {}, true},
		{"pending", func(f *fixture) { f.pvc.Status.Phase = corev1.ClaimPending }, false},
		{"no volume name", func(f *fixture) { f.pvc.Spec.VolumeName = "" }, false},
		{"foreign CSI", func(f *fixture) { f.pv.Spec.CSI.Driver = "other.driver" }, false},
		{"non CSI", func(f *fixture) { f.pv.Spec.CSI = nil }, false},
		{"empty handle", func(f *fixture) { f.pv.Spec.CSI.VolumeHandle = "" }, false},
		{"missing volume", func(f *fixture) { f.pv.Spec.CSI.VolumeHandle = "missing" }, false},
		{"missing PV", func(f *fixture) { f.pvc.Spec.VolumeName = "missing" }, false},
		{"released PV", func(f *fixture) { f.pv.Status.Phase = corev1.VolumeReleased }, false},
		{"different claim UID", func(f *fixture) { f.pv.Spec.ClaimRef.UID = "previous-claim" }, false},
		{"different claim namespace", func(f *fixture) { f.pv.Spec.ClaimRef.Namespace = "other" }, false},
		{"different claim name", func(f *fixture) { f.pv.Spec.ClaimRef.Name = "other" }, false},
		{"missing claim ref", func(f *fixture) { f.pv.Spec.ClaimRef = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.mutate(f)
			pvcStatus, pvStatus := f.pvc.Status, f.pv.Status
			if err := f.c.Update(t.Context(), f.pvc); err != nil {
				t.Fatal(err)
			}
			f.pvc.Status = pvcStatus
			if err := f.c.Status().Update(t.Context(), f.pvc); err != nil {
				t.Fatal(err)
			}
			if err := f.c.Update(t.Context(), f.pv); err != nil {
				t.Fatal(err)
			}
			f.pv.Status = pvStatus
			if err := f.c.Status().Update(t.Context(), f.pv); err != nil {
				t.Fatal(err)
			}
			// UID-derived names are decoys, even for restored PVCs.
			decoy := f.volume.DeepCopy()
			decoy.SetName("pvc-claim-uid")
			decoy.SetResourceVersion("")
			if err := f.c.Create(t.Context(), decoy); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			if tc.allowed {
				f.settings(t, "rustfs", 2)
			} else {
				f.settings(t, "default", 1)
			}
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(decoy), decoy); err != nil {
				t.Fatal(err)
			}
			if n, _, _ := unstructured.NestedInt64(
				decoy.Object,
				"spec",
				"numberOfReplicas",
			); n != 1 {
				t.Fatal("modified UID-derived decoy")
			}
		})
	}
}

func TestBackupTargetPatchRechecksPVBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(context.Context, client.Client, *corev1.PersistentVolume) error
	}{
		{"rebound", func(ctx context.Context, c client.Client, pv *corev1.PersistentVolume) error {
			pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: "app", Name: "new-claim", UID: "new-uid"}
			return c.Update(ctx, pv)
		}},
		{"deleted", func(ctx context.Context, c client.Client, pv *corev1.PersistentVolume) error {
			return c.Delete(ctx, pv)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			changed := false
			f.r.Reader = interceptor.NewClient(
				f.c,
				interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if changed || obj.GetObjectKind().GroupVersionKind() != BackupTargetGVK {
							return nil
						}
						pv := &corev1.PersistentVolume{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(f.pv), pv); err != nil {
							return err
						}
						changed = true
						return tc.change(ctx, c, pv)
					},
				},
			)
			f.reconcile(t)
			if !changed {
				t.Fatal("backup target lookup did not change the PV")
			}
			f.settings(t, "default", 1)
			if f.patches != 0 {
				t.Fatalf("patched the volume after the binding changed: %d patches", f.patches)
			}
		})
	}
}

func TestPendingClaimLaterBinds(t *testing.T) {
	f := newFixture(t)
	pvc := &corev1.PersistentVolumeClaim{}
	_ = f.c.Get(t.Context(), client.ObjectKeyFromObject(f.pvc), pvc)
	pvc.Status.Phase = corev1.ClaimPending
	_ = f.c.Status().Update(t.Context(), pvc)
	f.reconcile(t)
	f.settings(t, "default", 1)
	pvc.Status.Phase = corev1.ClaimBound
	_ = f.c.Status().Update(t.Context(), pvc)
	f.reconcile(t)
	f.settings(t, "rustfs", 2)
}

func TestConflictRechecksOptInAndPreservesConcurrentFields(t *testing.T) {
	for _, disable := range []bool{false, true} {
		t.Run(fmt.Sprintf("disable=%v", disable), func(t *testing.T) {
			f := newFixture(t)
			attempts := 0
			f.r.Client = interceptor.NewClient(
				f.c,
				interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						attempts++
						if attempts == 1 {
							current := f.getVolume(t)
							_ = unstructured.SetNestedField(
								current.Object,
								"concurrent-node",
								"spec",
								"nodeID",
							)
							if err := c.Update(ctx, current); err != nil {
								return err
							}
							if disable {
								f.metadata(t, map[string]string{EnabledLabel: "false"})
							}
							return kerror.NewConflict(
								kschema.GroupResource{Group: "longhorn.io", Resource: "volumes"},
								obj.GetName(),
								errors.New("injected conflict"),
							)
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				},
			)
			f.reconcile(t)
			if disable {
				f.settings(t, "default", 1)
				if attempts != 1 {
					t.Fatalf("patched after disabling: %d attempts", attempts)
				}
			} else {
				f.settings(t, "rustfs", 2)
				if attempts != 3 {
					t.Fatalf("expected conflict and two successful fields, got %d", attempts)
				}
			}
			if node, _, _ := unstructured.NestedString(
				f.getVolume(t).Object,
				"spec",
				"nodeID",
			); node != "concurrent-node" {
				t.Fatal("concurrent unrelated field lost")
			}
		})
	}
}

func TestPatchRejectionDoesNotBlockOtherField(t *testing.T) {
	f := newFixture(t)
	f.r.Client = interceptor.NewClient(
		f.c,
		interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				body, err := patch.Data(obj)
				if err != nil {
					return err
				}
				var data map[string]any
				_ = json.Unmarshal(body, &data)
				if _, ok := data["spec"].(map[string]any)["backupTargetName"]; ok {
					return kerror.NewForbidden(
						kschema.GroupResource{Group: "longhorn.io", Resource: "volumes"},
						obj.GetName(),
						errors.New("admission rejected field"),
					)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		},
	)
	_, err := f.r.Reconcile(
		t.Context(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
	)
	if err == nil {
		t.Fatal("patch rejection must trigger retry")
	}
	f.settings(t, "default", 2)
}

func TestRetryExhaustion(t *testing.T) {
	f := newFixture(t)
	attempts := 0
	f.r.Client = interceptor.NewClient(
		f.c,
		interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				attempts++
				return kerror.NewConflict(
					kschema.GroupResource{Group: "longhorn.io", Resource: "volumes"},
					obj.GetName(),
					errors.New("conflict"),
				)
			},
		},
	)
	_, err := f.r.Reconcile(
		t.Context(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
	)
	if !kerror.IsConflict(err) {
		t.Fatalf("expected retryable conflict, got %v", err)
	}
	if attempts < 4 {
		t.Fatalf("expected retries, got %d", attempts)
	}
	f.settings(t, "default", 1)
}

func TestLonghornNotFoundClassification(t *testing.T) {
	for _, lookup := range []struct {
		gvk           kschema.GroupVersionKind
		resource      string
		objectName    string
		field         string
		missingResult string
		wantReplicas  int64
	}{
		{BackupTargetGVK, "backuptargets", "rustfs", "backupTargetName", "invalid", 2},
		{VolumeGVK, "volumes", "restored-volume", "numberOfReplicas", "waiting", 1},
	} {
		resource := kschema.GroupResource{Group: lookup.gvk.Group, Resource: lookup.resource}
		for _, tc := range []struct {
			name       string
			readErr    error
			wantResult string
		}{
			{"missing object", kerror.NewNotFound(resource, lookup.objectName), lookup.missingResult},
			{"unserved API", kerror.NewGenericServerResponse(http.StatusNotFound, http.MethodGet, kschema.GroupResource{}, "", "", 0, false), "error"},
			{"unexpected HTTP 404", kerror.NewGenericServerResponse(http.StatusNotFound, http.MethodGet, resource, lookup.objectName, "Not Found", 0, true), "error"},
		} {
			t.Run(lookup.gvk.Kind+"/"+tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.r.Reader = interceptor.NewClient(
					f.c,
					interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if obj.GetObjectKind().GroupVersionKind() == lookup.gvk &&
								key.Name == lookup.objectName {
								return tc.readErr
							}
							return c.Get(ctx, key, obj, opts...)
						},
					},
				)
				result, err := f.r.Reconcile(
					t.Context(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
				)
				reconcileResult := "enabled"
				if tc.wantResult == "error" {
					reconcileResult = "error"
					if !errors.Is(err, tc.readErr) || result != (ctrl.Result{}) {
						t.Errorf(
							"expected API error and queue backoff, got result=%v err=%v",
							result,
							err,
						)
					}
				} else if err != nil || result.RequeueAfter != f.r.Config.ResyncInterval {
					t.Errorf("expected periodic retry, got result=%v err=%v", result, err)
				}
				if got := testutil.ToFloat64(
					f.r.Metrics.Reconciles.WithLabelValues(reconcileResult),
				); got != 1 {
					t.Errorf("reconciliations with result %q = %v, want 1", reconcileResult, got)
				}
				if got := testutil.ToFloat64(
					f.r.Metrics.Fields.WithLabelValues(lookup.field, tc.wantResult),
				); got != 1 {
					t.Errorf(
						"%s reconciliations with result %q = %v, want 1",
						lookup.field,
						tc.wantResult,
						got,
					)
				}
				f.settings(t, "default", lookup.wantReplicas)
			})
		}
	}
}

func TestBindingAPIErrorsAreRetried(t *testing.T) {
	for _, tc := range []struct{ resource, name string }{
		{"persistentvolumeclaims", "claim"},
		{"persistentvolumes", "pv"},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			f := newFixture(t)
			readErr := kerror.NewGenericServerResponse(
				http.StatusNotFound, http.MethodGet,
				kschema.GroupResource{Resource: tc.resource}, tc.name, "Not Found", 0, true,
			)
			initialRead := true
			f.r.Reader = interceptor.NewClient(
				f.c,
				interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if !initialRead && key.Name == tc.name {
							return readErr
						}
						initialRead = false
						return c.Get(ctx, key, obj, opts...)
					},
				},
			)
			result, err := f.r.Reconcile(
				t.Context(),
				ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
			)
			if !errors.Is(err, readErr) || result != (ctrl.Result{}) {
				t.Errorf("expected API error and queue backoff, got result=%v err=%v", result, err)
			}
			if f.patches != 0 {
				t.Errorf("patched the volume after a binding read failed")
			}
		})
	}
}

func TestBackupTargetAndLegacyValidation(t *testing.T) {
	f := newFixture(t)
	if err := CheckBackupTarget(
		t.Context(),
		f.c,
		"longhorn",
		"missing",
	); !kerror.IsNotFound(
		err,
	) {
		t.Fatalf("got %v", err)
	}
	if err := CheckBackupTarget(t.Context(), f.c, "longhorn", "default"); err != nil {
		t.Fatal(err)
	}
	v := f.getVolume(t)
	v.SetLabels(map[string]string{"longhorn.io/legacy-linked-clone": "true"})
	_ = f.c.Update(t.Context(), v)
	f.reconcile(t)
	f.settings(t, "rustfs", 1)
	f.metadata(t, map[string]string{EnabledLabel: "true", BackupTargetAnnotation: "missing"})
	f.reconcile(t)
	f.settings(t, "rustfs", 1)
	// Target creation makes the previously invalid override actionable.
	target := Resource(BackupTargetGVK)
	target.SetName("missing")
	target.SetNamespace("longhorn")
	_ = f.c.Create(t.Context(), target)
	f.reconcile(t)
	f.settings(t, "missing", 1)
}

func TestEventMapping(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	want := []ctrl.Request{{Namespace: "app", Name: "claim"}}
	if got := f.r.ClaimsForPV(ctx, f.pv); !reflect.DeepEqual(got, want) {
		t.Fatalf("PV map: %v", got)
	}
	if got := f.r.ClaimsForVolume(ctx, f.volume); !reflect.DeepEqual(got, want) {
		t.Fatalf("volume map: %v", got)
	}
	otherNamespace := f.volume.DeepCopy()
	otherNamespace.SetNamespace("other")
	if got := f.r.ClaimsForVolume(ctx, otherNamespace); len(got) != 0 {
		t.Fatal("mapped foreign namespace")
	}
	// Create a PVC with a backup target annotation to test ClaimsForTarget field index.
	pvcWithLabel := &corev1.PersistentVolumeClaim{
		Name:        "claim-with-label",
		Namespace:   "app",
		UID:         "claim-uid-2",
		Labels:      map[string]string{EnabledLabel: "true"},
		Annotations: map[string]string{BackupTargetAnnotation: "default"},
		Spec:        corev1.PersistentVolumeClaimSpec{VolumeName: "pv"},
		Status:      corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	if err := f.c.Create(ctx, pvcWithLabel); err != nil {
		t.Fatal(err)
	}
	target := Resource(BackupTargetGVK)
	target.SetNamespace("longhorn")
	target.SetName("default")
	wantWithLabel := []ctrl.Request{
		{Namespace: "app", Name: "claim-with-label"},
	}
	if got := f.r.ClaimsForTarget(ctx, target); !reflect.DeepEqual(got, wantWithLabel) {
		t.Fatalf("target map: %v", got)
	}
	// Disable the PVC and verify it's no longer mapped.
	pvcWithLabel.Labels = nil
	if err := f.c.Update(ctx, pvcWithLabel); err != nil {
		t.Fatal(err)
	}
	if got := f.r.ClaimsForTarget(ctx, target); len(got) != 0 {
		t.Fatal("mapped disabled target")
	}
	f.metadata(t, nil)
	if got := f.r.ClaimsForPV(ctx, f.pv); len(got) != 0 {
		t.Fatal("mapped disabled PVC")
	}
	if got := f.r.ClaimsForVolume(ctx, f.volume); len(got) != 0 {
		t.Fatal("mapped disabled volume")
	}
}

func TestSingleOverrides(t *testing.T) {
	for _, tc := range []struct {
		annotation, value, target string
		replicas                  int64
	}{
		{BackupTargetAnnotation, "default", "default", 2},
		{ReplicasAnnotation, "4", "rustfs", 4},
	} {
		t.Run(tc.annotation, func(t *testing.T) {
			f := newFixture(t)
			f.metadata(t, map[string]string{EnabledLabel: "true", tc.annotation: tc.value})
			f.reconcile(t)
			f.settings(t, tc.target, tc.replicas)
		})
	}
}

func TestDeletingResourcesAndMissingClaim(t *testing.T) {
	for _, resource := range []string{"claim", "pv", "volume", "target"} {
		t.Run(resource, func(t *testing.T) {
			f := newFixture(t)
			var obj client.Object
			switch resource {
			case "claim":
				obj = &corev1.PersistentVolumeClaim{
					Namespace: "app", Name: "claim",
				}
			case "pv":
				obj = &corev1.PersistentVolume{Name: "pv"}
			case "volume":
				obj = f.volume.DeepCopy()
			case "target":
				obj = Resource(BackupTargetGVK)
				obj.SetName("rustfs")
				obj.SetNamespace("longhorn")
			}
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatal(err)
			}
			obj.SetFinalizers([]string{"test/hold"})
			if err := f.c.Update(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			if err := f.c.Delete(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			if resource == "target" {
				f.settings(t, "default", 2)
				if err := CheckBackupTarget(t.Context(), f.c, "longhorn", "rustfs"); err == nil {
					t.Fatal("deleting target accepted at startup")
				}
			} else {
				f.settings(t, "default", 1)
			}
		})
	}
	f := newFixture(t)
	if err := f.c.Delete(t.Context(), f.pvc); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.settings(t, "default", 1)
}

func TestConflictRechecksChangedOverrides(t *testing.T) {
	f := newFixture(t)
	first := true
	f.r.Client = interceptor.NewClient(
		f.c,
		interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if first {
					first = false
					f.metadata(
						t,
						map[string]string{
							EnabledLabel:           "true",
							BackupTargetAnnotation: "default",
							ReplicasAnnotation:     "4",
						},
					)
					return kerror.NewConflict(
						kschema.GroupResource{Group: "longhorn.io", Resource: "volumes"},
						obj.GetName(),
						errors.New("conflict"),
					)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		},
	)
	f.reconcile(t)
	f.settings(t, "default", 4)
}

// Errors reading the initial PVC must be visible in the same error counter as
// failures resolving and patching the volume. A deleted PVC is a normal no-op.
func TestInitialClaimReadErrorMetrics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		readErr   error
		wantError bool
	}{
		{"forbidden", kerror.NewForbidden(kschema.GroupResource{Resource: "persistentvolumeclaims"}, "claim", errors.New("denied")), true},
		{"deadline", context.DeadlineExceeded, true},
		{"unserved API", kerror.NewGenericServerResponse(http.StatusNotFound, http.MethodGet, kschema.GroupResource{}, "", "", 0, false), true},
		{"unexpected HTTP 404", kerror.NewGenericServerResponse(http.StatusNotFound, http.MethodGet, kschema.GroupResource{Resource: "persistentvolumeclaims"}, "claim", "Not Found", 0, true), true},
		{"not found", kerror.NewNotFound(kschema.GroupResource{Resource: "persistentvolumeclaims"}, "claim"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.r.Reader = interceptor.NewClient(
				f.c,
				interceptor.Funcs{
					Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
						if _, ok := obj.(*corev1.PersistentVolumeClaim); !ok {
							t.Fatal("read beyond the failed initial claim lookup")
						}
						return tc.readErr
					},
				},
			)
			result, err := f.r.Reconcile(
				t.Context(),
				ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pvc)},
			)
			wantCount := float64(0)
			if tc.wantError {
				wantCount = 1
				if !errors.Is(err, tc.readErr) {
					t.Fatalf("read error not preserved: got %v, want %v", err, tc.readErr)
				}
			} else if err != nil {
				t.Fatalf("deleted claim returned an error: %v", err)
			}
			if got := testutil.ToFloat64(
				f.r.Metrics.Reconciles.WithLabelValues("error"),
			); got != wantCount {
				t.Errorf("error reconciliations = %v, want %v", got, wantCount)
			}
			if result != (ctrl.Result{}) || f.patches != 0 {
				t.Fatalf("failed lookup scheduled work: result=%v patches=%d", result, f.patches)
			}
			if got := testutil.CollectAndCount(f.r.Metrics.Fields); got != 0 {
				t.Fatalf("recorded field outcomes before resolving the claim: %d", got)
			}
		})
	}
}

func TestDryRunLeavesVolumeUnchanged(t *testing.T) {
	f := newFixture(t)
	f.r.Config.DryRun = true
	before := f.getVolume(t)
	if result := f.reconcile(t); result.RequeueAfter != f.r.Config.ResyncInterval {
		t.Fatal("missing periodic retry")
	}
	if f.patches != 0 {
		t.Fatalf("dry run wrote %d patches", f.patches)
	}
	if after := f.getVolume(t); !reflect.DeepEqual(before.Object, after.Object) {
		t.Fatalf("dry run changed the volume: %v", after.Object)
	}
	for _, field := range []string{"backupTargetName", "numberOfReplicas"} {
		if got := testutil.ToFloat64(
			f.r.Metrics.Fields.WithLabelValues(field, "dry-run"),
		); got != 1 {
			t.Fatalf("%s dry-run count = %v, want 1", field, got)
		}
	}
}
