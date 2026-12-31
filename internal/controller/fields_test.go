package controller

import (
	"reflect"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (f *fixture) specField(t *testing.T, field string) any {
	t.Helper()
	value, _, err := unstructured.NestedFieldNoCopy(f.getVolume(t).Object, "spec", field)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func (f *fixture) updateVolume(t *testing.T, mutate func(v *unstructured.Unstructured)) {
	t.Helper()
	v := f.getVolume(t)
	mutate(v)
	if err := f.c.Update(t.Context(), v); err != nil {
		t.Fatal(err)
	}
}

func TestOptionalFieldsLifecycle(t *testing.T) {
	for _, tc := range []struct {
		annotation, value, field string
		want                     any
	}{
		{DataLocalityAnnotation, "best-effort", "dataLocality", "best-effort"},
		{ReplicaAutoBalanceAnnotation, "least-effort", "replicaAutoBalance", "least-effort"},
		{ReplicaSoftAntiAffinityAnnotation, "enabled", "replicaSoftAntiAffinity", "enabled"},
		{ReplicaZoneSoftAntiAffinityAnnotation, "disabled", "replicaZoneSoftAntiAffinity", "disabled"},
		{ReplicaDiskSoftAntiAffinityAnnotation, "ignored", "replicaDiskSoftAntiAffinity", "ignored"},
		{SnapshotDataIntegrityAnnotation, "fast-check", "snapshotDataIntegrity", "fast-check"},
		{UnmapMarkSnapChainRemovedAnnotation, "enabled", "unmapMarkSnapChainRemoved", "enabled"},
		{OfflineRebuildingAnnotation, "enabled", "offlineRebuilding", "enabled"},
		{FreezeFilesystemForSnapshotAnnotation, "disabled", "freezeFilesystemForSnapshot", "disabled"},
		{SnapshotMaxCountAnnotation, "250", "snapshotMaxCount", int64(250)},
		{SnapshotMaxSizeAnnotation, "2Gi", "snapshotMaxSize", "2147483648"},
		{SnapshotMaxSizeAnnotation, "0", "snapshotMaxSize", "0"},
		{RebuildConcurrentSyncLimitAnnotation, "5", "rebuildConcurrentSyncLimit", int64(5)},
		{ReplicaRebuildingBandwidthLimitAnnotation, "0", "replicaRebuildingBandwidthLimit", int64(0)},
		{UblkQueueDepthAnnotation, "128", "ublkQueueDepth", int64(128)},
		{UblkNumberOfQueueAnnotation, "4", "ublkNumberOfQueue", int64(4)},
	} {
		t.Run(tc.annotation+"="+tc.value, func(t *testing.T) {
			f := newFixture(t)
			f.reconcile(t)
			if got := f.specField(t, tc.field); got != nil && tc.field != "dataLocality" {
				t.Fatalf("unannotated optional field was set: %v", got)
			}
			before := f.patches
			f.metadata(t, map[string]string{EnabledLabel: "true", tc.annotation: tc.value})
			f.reconcile(t)
			if got := f.specField(t, tc.field); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %s=%#v, want %#v", tc.field, got, tc.want)
			}
			if f.patches != before+1 {
				t.Fatalf("expected one patch, got %d", f.patches-before)
			}
			if got := testutil.ToFloat64(
				f.r.Metrics.Fields.WithLabelValues(tc.field, "patched"),
			); got != 1 {
				t.Fatalf("patched metric = %v", got)
			}
			f.reconcile(t)
			if f.patches != before+1 {
				t.Fatal("no-op reconcile wrote a patch")
			}
			// Removing an optional annotation stops enforcement and keeps the value.
			f.metadata(t, map[string]string{EnabledLabel: "true"})
			f.updateVolume(t, func(v *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(v.Object, "manual", "spec", tc.field)
			})
			f.reconcile(t)
			if got := f.specField(t, tc.field); got != "manual" {
				t.Fatalf("unannotated field was enforced: %v", got)
			}
		})
	}
}

func TestOptionalFieldsDriftAndDisable(t *testing.T) {
	f := newFixture(t)
	f.metadata(
		t,
		map[string]string{
			EnabledLabel:                 "true",
			SnapshotMaxCountAnnotation:   "100",
			ReplicaAutoBalanceAnnotation: "best-effort",
		},
	)
	f.reconcile(t)
	f.updateVolume(t, func(v *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(v.Object, int64(10), "spec", "snapshotMaxCount")
		_ = unstructured.SetNestedField(v.Object, "disabled", "spec", "replicaAutoBalance")
	})
	f.reconcile(t)
	if f.specField(t, "snapshotMaxCount") != int64(100) ||
		f.specField(t, "replicaAutoBalance") != "best-effort" {
		t.Fatal("drift was not corrected")
	}
	f.metadata(t, map[string]string{EnabledLabel: "false", SnapshotMaxCountAnnotation: "50"})
	f.reconcile(t)
	if f.specField(t, "snapshotMaxCount") != int64(100) {
		t.Fatal("disabled claim was enforced")
	}
}

func TestOptionalFieldsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name, annotation, value, field string
		mutate                         func(v *unstructured.Unstructured)
	}{
		{"empty enum", ReplicaAutoBalanceAnnotation, "", "replicaAutoBalance", nil},
		{"unknown enum", ReplicaAutoBalanceAnnotation, "Best-Effort", "replicaAutoBalance", nil},
		{"enum outside field", ReplicaSoftAntiAffinityAnnotation, "best-effort", "replicaSoftAntiAffinity", nil},
		{"integrity mode outside other fields", OfflineRebuildingAnnotation, "fast-check", "offlineRebuilding", nil},
		{"low snapshot count", SnapshotMaxCountAnnotation, "1", "snapshotMaxCount", nil},
		{"high snapshot count", SnapshotMaxCountAnnotation, "251", "snapshotMaxCount", nil},
		{"signed snapshot count", SnapshotMaxCountAnnotation, "+5", "snapshotMaxCount", nil},
		{"empty snapshot count", SnapshotMaxCountAnnotation, "", "snapshotMaxCount", nil},
		{"high sync limit", RebuildConcurrentSyncLimitAnnotation, "6", "rebuildConcurrentSyncLimit", nil},
		{"overflow bandwidth", ReplicaRebuildingBandwidthLimitAnnotation, "99999999999999999999", "replicaRebuildingBandwidthLimit", nil},
		{"small ublk depth", UblkQueueDepthAnnotation, "16", "ublkQueueDepth", nil},
		{"large ublk queues", UblkNumberOfQueueAnnotation, "2147483648", "ublkNumberOfQueue", nil},
		{"bad size", SnapshotMaxSizeAnnotation, "lots", "snapshotMaxSize", nil},
		{"unit without size", SnapshotMaxSizeAnnotation, "Gi", "snapshotMaxSize", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "4294967296", "spec", "snapshotMaxSize")
		}},
		{"exponent without size", SnapshotMaxSizeAnnotation, "e9", "snapshotMaxSize", nil},
		{"negative size", SnapshotMaxSizeAnnotation, "-1Gi", "snapshotMaxSize", nil},
		{"fractional size", SnapshotMaxSizeAnnotation, "1m", "snapshotMaxSize", nil},
		{"fractional bytes above size floor", SnapshotMaxSizeAnnotation, "2.0001Gi", "snapshotMaxSize", nil},
		{"fractional bytes near an integer", SnapshotMaxSizeAnnotation, "2147483647.9999999999", "snapshotMaxSize", nil},
		{"binary size overflow", SnapshotMaxSizeAnnotation, "8Ei", "snapshotMaxSize", nil},
		{"decimal size overflow", SnapshotMaxSizeAnnotation, "9223372036854775808", "snapshotMaxSize", nil},
		{"size below twice volume", SnapshotMaxSizeAnnotation, "2047Mi", "snapshotMaxSize", nil},
		{"bandwidth on v1", ReplicaRebuildingBandwidthLimitAnnotation, "100", "replicaRebuildingBandwidthLimit", nil},
		{"unmap on v2", UnmapMarkSnapChainRemovedAnnotation, "enabled", "unmapMarkSnapChainRemoved", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "v2", "spec", "dataEngine")
		}},
		{"zone pinned", ReplicaZoneSoftAntiAffinityAnnotation, "disabled", "replicaZoneSoftAntiAffinity", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(v.Object, []any{map[string]any{"zone": "a"}, map[string]any{"zone": "a", "region": "r"}}, "spec", "topologyRequirement")
		}},
		{"strict local attached", DataLocalityAnnotation, "strict-local", "dataLocality", nil},
		{"strict local replicas", DataLocalityAnnotation, "strict-local", "dataLocality", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "detached", "status", "state")
			_ = unstructured.SetNestedField(v.Object, int64(3), "spec", "numberOfReplicas")
		}},
		{"leave strict local attached", DataLocalityAnnotation, "best-effort", "dataLocality", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "strict-local", "spec", "dataLocality")
		}},
		{"sharded locality", DataLocalityAnnotation, "best-effort", "dataLocality", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "sharded", "spec", "dataLayout", "type")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.mutate != nil {
				f.updateVolume(t, tc.mutate)
			}
			before := f.specField(t, tc.field)
			f.metadata(t, map[string]string{EnabledLabel: "true", tc.annotation: tc.value})
			f.reconcile(t)
			if got := f.specField(t, tc.field); !reflect.DeepEqual(got, before) {
				t.Fatalf("invalid value changed %s to %#v", tc.field, got)
			}
			if got := testutil.ToFloat64(
				f.r.Metrics.Fields.WithLabelValues(tc.field, "invalid"),
			); got != 1 {
				t.Fatalf("invalid metric = %v", got)
			}
			// Invalid optional fields do not block the default-managed fields.
			if tc.field != "dataLocality" {
				f.settings(t, "rustfs", 2)
			}
		})
	}
}

func TestOptionalFieldsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, annotation, value, field string
		want                           any
		mutate                         func(v *unstructured.Unstructured)
	}{
		{"bandwidth on v2", ReplicaRebuildingBandwidthLimitAnnotation, "100", "replicaRebuildingBandwidthLimit", int64(100), func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "v2", "spec", "dataEngine")
		}},
		{"unmap disabled on v2", UnmapMarkSnapChainRemovedAnnotation, "disabled", "unmapMarkSnapChainRemoved", "disabled", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "v2", "spec", "dataEngine")
		}},
		{"zone pinned enabled", ReplicaZoneSoftAntiAffinityAnnotation, "enabled", "replicaZoneSoftAntiAffinity", "enabled", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(v.Object, []any{map[string]any{"zone": "a"}}, "spec", "topologyRequirement")
		}},
		{"multiple zones", ReplicaZoneSoftAntiAffinityAnnotation, "disabled", "replicaZoneSoftAntiAffinity", "disabled", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(v.Object, []any{map[string]any{"zone": "a"}, map[string]any{"zone": "b"}}, "spec", "topologyRequirement")
		}},
		{"region only", ReplicaZoneSoftAntiAffinityAnnotation, "disabled", "replicaZoneSoftAntiAffinity", "disabled", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(v.Object, []any{map[string]any{"region": "r"}}, "spec", "topologyRequirement")
		}},
		{"strict local detached", DataLocalityAnnotation, "strict-local", "dataLocality", "strict-local", func(v *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(v.Object, "detached", "status", "state")
		}},
		{"size exactly twice volume", SnapshotMaxSizeAnnotation, "2Gi", "snapshotMaxSize", "2147483648", nil},
		{"zero size with unit", SnapshotMaxSizeAnnotation, "0Gi", "snapshotMaxSize", "0", nil},
		{"fractional GiB with whole bytes", SnapshotMaxSizeAnnotation, "2.5Gi", "snapshotMaxSize", "2684354560", nil},
		{"whole bytes with decimal point", SnapshotMaxSizeAnnotation, "2147483648.0", "snapshotMaxSize", "2147483648", nil},
		{"whole bytes with decimal exponent", SnapshotMaxSizeAnnotation, "21474836480e-1", "snapshotMaxSize", "2147483648", nil},
		{"largest int64 byte size", SnapshotMaxSizeAnnotation, "9223372036854775807", "snapshotMaxSize", "9223372036854775807", nil},
		{"largest int64 byte size in KiB", SnapshotMaxSizeAnnotation, "9007199254740991.9990234375Ki", "snapshotMaxSize", "9223372036854775807", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.mutate != nil {
				f.updateVolume(t, tc.mutate)
			}
			f.metadata(
				t,
				map[string]string{
					EnabledLabel:       "true",
					ReplicasAnnotation: "1",
					tc.annotation:      tc.value,
				},
			)
			f.reconcile(t)
			if got := f.specField(t, tc.field); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %s=%#v, want %#v", tc.field, got, tc.want)
			}
		})
	}
}

func TestUblkZeroMatchesAbsentFields(t *testing.T) {
	for _, tc := range []struct {
		annotation, field string
		nonzero           int64
	}{
		{UblkQueueDepthAnnotation, "ublkQueueDepth", 64},
		{UblkNumberOfQueueAnnotation, "ublkNumberOfQueue", 4},
	} {
		t.Run(tc.field, func(t *testing.T) {
			f := newFixture(t)
			f.reconcile(t)
			before := f.patches
			f.metadata(t, map[string]string{EnabledLabel: "true", tc.annotation: "0"})
			f.reconcile(t)
			if f.patches != before {
				t.Fatalf("patched absent %s to zero", tc.field)
			}
			if got := testutil.ToFloat64(
				f.r.Metrics.Fields.WithLabelValues(tc.field, "unchanged"),
			); got != 1 {
				t.Fatalf("unchanged metric = %v, want 1", got)
			}

			f.updateVolume(t, func(v *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(v.Object, tc.nonzero, "spec", tc.field)
			})
			f.reconcile(t)
			if got := f.specField(t, tc.field); got != int64(0) {
				t.Fatalf("got %s = %v after reset, want 0", tc.field, got)
			}
		})
	}
}

func TestStrictLocalConflictsWithDesiredReplicas(t *testing.T) {
	for _, tc := range []struct {
		name         string
		override     *string
		legacyClone  bool
		wantLocality string
		wantReplicas int64
	}{
		{"inherited replica count", nil, false, "disabled", 2},
		{"explicit replica count", new("3"), false, "disabled", 3},
		{"one replica", new("1"), false, "strict-local", 1},
		{"invalid replica override", new("bad"), false, "strict-local", 1},
		{"legacy linked clone", nil, true, "strict-local", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.updateVolume(t, func(v *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(v.Object, "detached", "status", "state")
				if tc.legacyClone {
					v.SetLabels(map[string]string{legacyLinkedCloneLabel: "true"})
				}
			})
			metadata := map[string]string{
				EnabledLabel:           "true",
				DataLocalityAnnotation: "strict-local",
			}
			if tc.override != nil {
				metadata[ReplicasAnnotation] = *tc.override
			}
			f.metadata(t, metadata)
			f.reconcile(t)
			if got := f.specField(t, "dataLocality"); got != tc.wantLocality {
				t.Errorf("dataLocality = %v, want %s", got, tc.wantLocality)
			}
			f.settings(t, "rustfs", tc.wantReplicas)
		})
	}
}

func TestDataLocalityAndAccessMode(t *testing.T) {
	for _, tc := range []struct {
		name, locality, want string
		migratable           *bool
	}{
		{"non-migratable RWX", "strict-local", "disabled", new(false)},
		{"implicit non-migratable RWX", "strict-local", "disabled", nil},
		{"migratable RWX", "strict-local", "strict-local", new(true)},
		{"best-effort RWX", "best-effort", "best-effort", new(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.updateVolume(t, func(v *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(v.Object, "detached", "status", "state")
				_ = unstructured.SetNestedField(v.Object, "rwx", "spec", "accessMode")
				if tc.migratable != nil {
					_ = unstructured.SetNestedField(v.Object, *tc.migratable, "spec", "migratable")
				}
			})
			f.metadata(
				t,
				map[string]string{
					EnabledLabel:           "true",
					DataLocalityAnnotation: tc.locality,
					ReplicasAnnotation:     "1",
				},
			)
			f.reconcile(t)
			if got := f.specField(t, "dataLocality"); got != tc.want {
				t.Errorf("dataLocality = %v, want %s", got, tc.want)
			}
			if tc.locality != tc.want {
				if got := testutil.ToFloat64(
					f.r.Metrics.Fields.WithLabelValues("dataLocality", "invalid"),
				); got != 1 {
					t.Errorf("invalid dataLocality metric = %v, want 1", got)
				}
			}
			f.settings(t, "rustfs", 1)
		})
	}
}

func TestLeavingStrictLocalRaisesReplicasInOnePass(t *testing.T) {
	f := newFixture(t)
	f.updateVolume(t, func(v *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(v.Object, "strict-local", "spec", "dataLocality")
		_ = unstructured.SetNestedField(v.Object, "detached", "status", "state")
	})
	f.metadata(
		t,
		map[string]string{
			EnabledLabel:           "true",
			DataLocalityAnnotation: "best-effort",
			ReplicasAnnotation:     "3",
		},
	)
	f.reconcile(t)
	if got := f.specField(t, "dataLocality"); got != "best-effort" {
		t.Fatalf("dataLocality = %v", got)
	}
	f.settings(t, "rustfs", 3)
}

func TestOptionalFieldsDryRun(t *testing.T) {
	f := newFixture(t)
	f.r.Config.DryRun = true
	f.metadata(t, map[string]string{EnabledLabel: "true", SnapshotMaxCountAnnotation: "10"})
	f.reconcile(t)
	if f.patches != 0 || f.specField(t, "snapshotMaxCount") != nil {
		t.Fatal("dry run changed the volume")
	}
	if got := testutil.ToFloat64(
		f.r.Metrics.Fields.WithLabelValues("snapshotMaxCount", "dry-run"),
	); got != 1 {
		t.Fatalf("dry-run metric = %v", got)
	}
}

func TestVolumeFieldAnnotationsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range volumeFields {
		if seen[f.annotation] || seen[f.name] {
			t.Fatalf("duplicate field or annotation: %s %s", f.name, f.annotation)
		}
		seen[f.annotation], seen[f.name] = true, true
	}
}
