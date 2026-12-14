package scale

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/cmd/compute/util"
)

const testWorkload = "web"

func placement(name string, min int32, max *int32, metrics ...computev1alpha.MetricSpec) computev1alpha.WorkloadPlacement {
	return computev1alpha.WorkloadPlacement{
		Name: name,
		ScaleSettings: computev1alpha.HorizontalScaleSettings{
			MinReplicas:              min,
			MaxReplicas:              max,
			Metrics:                  metrics,
			InstanceManagementPolicy: computev1alpha.OrderedReadyInstanceManagementPolicyType,
		},
	}
}

const (
	flagMin = "min"
	flagMax = "max"
)

func cpu70() computev1alpha.MetricSpec {
	return computev1alpha.MetricSpec{Resource: &computev1alpha.ResourceMetricSource{
		Name:   corev1.ResourceCPU,
		Target: computev1alpha.MetricTarget{AverageUtilization: ptr.To[int32](70)},
	}}
}

// fixture is a fake API server holding one workload with the given
// placements. It records the body of every patch sent to it, and runs
// afterGet, if set, once after the command's first read of the workload.
type fixture struct {
	client   client.Client
	patches  [][]map[string]any
	updates  int
	afterGet func(context.Context, client.WithWatch)
}

func newFixture(t *testing.T, placements ...computev1alpha.WorkloadPlacement) *fixture {
	t.Helper()

	s := runtime.NewScheme()
	require.NoError(t, computev1alpha.AddToScheme(s))

	workload := &computev1alpha.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: testWorkload, Namespace: util.ResourceNamespace},
		Spec:       computev1alpha.WorkloadSpec{Placements: placements},
	}

	f := &fixture{}
	f.client = fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(workload).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if f.afterGet != nil {
					afterGet := f.afterGet
					f.afterGet = nil
					afterGet(ctx, c)
				}
				return nil
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				f.updates++
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				require.Equal(t, types.JSONPatchType, patch.Type())
				data, err := patch.Data(obj)
				require.NoError(t, err)
				var ops []map[string]any
				require.NoError(t, json.Unmarshal(data, &ops))
				f.patches = append(f.patches, ops)
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	return f
}

func (f *fixture) stored(t *testing.T) computev1alpha.Workload {
	t.Helper()
	var w computev1alpha.Workload
	require.NoError(t, f.client.Get(context.Background(),
		types.NamespacedName{Namespace: util.ResourceNamespace, Name: testWorkload}, &w))
	return w
}

// scaleCmd returns the scale command with the given flags set, and the buffer
// its output goes to.
func scaleCmd(t *testing.T, flags map[string]string) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	cmd := Command()
	for name, value := range flags {
		require.NoError(t, cmd.Flags().Set(name, value))
	}
	var out bytes.Buffer
	cmd.SetOut(&out)
	return cmd, &out
}

func run(t *testing.T, f *fixture, flags map[string]string) (string, error) {
	t.Helper()
	cmd, out := scaleCmd(t, flags)
	get := func(name string) int32 {
		v, err := cmd.Flags().GetInt32(name)
		require.NoError(t, err)
		return v
	}
	err := scaleWorkload(context.Background(), f.client, cmd, "proj", testWorkload,
		get(flagMin), get(flagMax), get("cpu-percent"), get("memory-percent"))
	return out.String(), err
}

func op(operation, path string, value any) map[string]any {
	o := map[string]any{"op": operation, "path": path}
	if value != nil {
		o["value"] = value
	}
	return o
}

func TestScale_PatchesOnlyTheReplicaCountThatChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 1, nil))

	out, err := run(t, f, map[string]string{flagMin: "2"})
	require.NoError(t, err)

	require.Len(t, f.patches, 1)
	assert.Equal(t, []map[string]any{
		op("test", "/spec/placements/0/name", "dfw"),
		op("replace", "/spec/placements/0/scaleSettings/minReplicas", float64(2)),
	}, f.patches[0])
	assert.Zero(t, f.updates)
	assert.Equal(t, int32(2), f.stored(t).Spec.Placements[0].ScaleSettings.MinReplicas)
	assert.Contains(t, out, `Scaled workload "web" — min=2 across 1 placement(s).`)
}

func TestScale_SkipsPlacementsAlreadyAtTheTarget(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, nil), placement("ams", 1, nil), placement("sin", 3, nil))

	_, err := run(t, f, map[string]string{flagMin: "2"})
	require.NoError(t, err)

	require.Len(t, f.patches, 1)
	assert.Equal(t, []map[string]any{
		op("test", "/spec/placements/1/name", "ams"),
		op("replace", "/spec/placements/1/scaleSettings/minReplicas", float64(2)),
		op("test", "/spec/placements/2/name", "sin"),
		op("replace", "/spec/placements/2/scaleSettings/minReplicas", float64(2)),
	}, f.patches[0])
	for _, p := range f.stored(t).Spec.Placements {
		assert.Equal(t, int32(2), p.ScaleSettings.MinReplicas, p.Name)
	}
}

func TestScale_EnablesAutoscaling(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, nil))

	out, err := run(t, f, map[string]string{flagMax: "10", "cpu-percent": "70"})
	require.NoError(t, err)

	require.Len(t, f.patches, 1)
	assert.Equal(t, []map[string]any{
		op("test", "/spec/placements/0/name", "dfw"),
		op("add", "/spec/placements/0/scaleSettings/maxReplicas", float64(10)),
		op("add", "/spec/placements/0/scaleSettings/metrics", []any{map[string]any{
			"resource": map[string]any{"name": "cpu", "target": map[string]any{"averageUtilization": float64(70)}},
		}}),
	}, f.patches[0])
	got := f.stored(t).Spec.Placements[0].ScaleSettings
	assert.Equal(t, ptr.To[int32](10), got.MaxReplicas)
	assert.Equal(t, []computev1alpha.MetricSpec{cpu70()}, got.Metrics)
	assert.Contains(t, out, "min=2, max=10 (cpu@70%)")
}

func TestScale_ChangesTheMaxOfAnAutoscaledPlacement(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, ptr.To[int32](5), cpu70()))

	_, err := run(t, f, map[string]string{flagMax: "8"})
	require.NoError(t, err)

	require.Len(t, f.patches, 1)
	assert.Equal(t, []map[string]any{
		op("test", "/spec/placements/0/name", "dfw"),
		op("replace", "/spec/placements/0/scaleSettings/maxReplicas", float64(8)),
	}, f.patches[0])
}

func TestScale_DisablesAutoscaling(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, ptr.To[int32](5), cpu70()))

	_, err := run(t, f, map[string]string{flagMax: "0"})
	require.NoError(t, err)

	require.Len(t, f.patches, 1)
	assert.Equal(t, []map[string]any{
		op("test", "/spec/placements/0/name", "dfw"),
		op("remove", "/spec/placements/0/scaleSettings/maxReplicas", nil),
		op("remove", "/spec/placements/0/scaleSettings/metrics", nil),
	}, f.patches[0])
	got := f.stored(t).Spec.Placements[0].ScaleSettings
	assert.Nil(t, got.MaxReplicas)
	assert.Empty(t, got.Metrics)
}

func TestScale_ChangesOnlyTheTargetMetric(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, ptr.To[int32](5), cpu70()))

	_, err := run(t, f, map[string]string{"cpu-percent": "50"})
	require.NoError(t, err)

	require.Len(t, f.patches, 1)
	assert.Equal(t, []map[string]any{
		op("test", "/spec/placements/0/name", "dfw"),
		op("replace", "/spec/placements/0/scaleSettings/metrics", []any{map[string]any{
			"resource": map[string]any{"name": "cpu", "target": map[string]any{"averageUtilization": float64(50)}},
		}}),
	}, f.patches[0])
}

func TestScale_NothingToChange(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, nil), placement("ams", 2, nil))

	out, err := run(t, f, map[string]string{flagMin: "2"})
	require.NoError(t, err)

	assert.Empty(t, f.patches)
	assert.Zero(t, f.updates)
	assert.Equal(t, "Workload \"web\" already has min=2 across 2 placement(s); nothing to change.\n", out)
}

func TestScale_FailsWhenPlacementsWereReordered(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 1, nil), placement("ams", 2, nil))
	f.afterGet = func(ctx context.Context, c client.WithWatch) {
		var w computev1alpha.Workload
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: util.ResourceNamespace, Name: testWorkload}, &w))
		w.Spec.Placements[0], w.Spec.Placements[1] = w.Spec.Placements[1], w.Spec.Placements[0]
		require.NoError(t, c.Update(ctx, &w))
	}

	_, err := run(t, f, map[string]string{flagMin: "2"})
	require.ErrorContains(t, err, "updating workload")

	got := f.stored(t).Spec.Placements
	assert.Equal(t, "ams", got[0].Name)
	assert.Equal(t, int32(2), got[0].ScaleSettings.MinReplicas)
	assert.Equal(t, "dfw", got[1].Name)
	assert.Equal(t, int32(1), got[1].ScaleSettings.MinReplicas)
}

func TestScale_RejectsInvalidSettingsWithoutWriting(t *testing.T) {
	t.Parallel()
	f := newFixture(t, placement("dfw", 2, nil))

	_, err := run(t, f, map[string]string{flagMax: "10"})
	require.ErrorContains(t, err, `placement "dfw"`)
	assert.Empty(t, f.patches)
}

func TestScale_WorkloadNotFound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cmd, _ := scaleCmd(t, map[string]string{flagMin: "2"})

	err := scaleWorkload(context.Background(), f.client, cmd, "proj", "missing", 2, 0, 0, 0)
	require.EqualError(t, err, `workload "missing" not found in project proj`)
}
