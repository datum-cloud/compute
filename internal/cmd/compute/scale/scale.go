package scale

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/cmd/compute/util"
)

func Command() *cobra.Command {
	var min, max, cpuPercent, memoryPercent int32

	cmd := &cobra.Command{
		Use:   "scale <workload-name>",
		Short: "Adjust replica counts or autoscaling settings for a workload",
		Args:  cobra.ExactArgs(1),
		Example: `  datumctl compute scale api --min=4
  datumctl compute scale api --max=10 --cpu-percent=70
  datumctl compute scale api --max=0   # disable autoscaling`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScale(cmd, args, min, max, cpuPercent, memoryPercent)
		},
		ValidArgsFunction: util.CompleteWorkloadNames,
	}

	util.AddScaleFlags(cmd, &min, &max, &cpuPercent, &memoryPercent, 0)

	return cmd
}

func runScale(cmd *cobra.Command, args []string, min, max, cpuPercent, memoryPercent int32) error {
	flags := cmd.Flags()
	if !flags.Changed("min") && !flags.Changed("max") && !flags.Changed("cpu-percent") && !flags.Changed("memory-percent") {
		return fmt.Errorf("at least one of --min, --max, --cpu-percent, or --memory-percent must be set")
	}
	if flags.Changed("min") && min <= 0 {
		return fmt.Errorf("min replicas must be at least 1")
	}

	project := util.ProjectFromCmd(cmd)

	c, err := util.NewClient(project)
	if err != nil {
		return err
	}

	return scaleWorkload(context.Background(), c, cmd, project, args[0], min, max, cpuPercent, memoryPercent)
}

// scaleWorkload applies the scale flags set on cmd to every placement of the
// workload. It sends a JSON patch holding only the scale settings that change,
// so the request says what it does, and writes nothing when none change.
func scaleWorkload(
	ctx context.Context,
	c client.Client,
	cmd *cobra.Command,
	project, workloadName string,
	min, max, cpuPercent, memoryPercent int32,
) error {
	out := cmd.OutOrStdout()

	var workload computev1alpha.Workload
	if err := c.Get(ctx, types.NamespacedName{Namespace: util.ResourceNamespace, Name: workloadName}, &workload); err != nil {
		if k8serrors.IsNotFound(err) {
			return fmt.Errorf("workload %q not found in project %s", workloadName, project)
		}
		return fmt.Errorf("getting workload: %w", err)
	}

	if len(workload.Spec.Placements) == 0 {
		_, _ = fmt.Fprintln(out, "workload has no placements; nothing to scale")
		return nil
	}

	var (
		patch []patchOperation
		first computev1alpha.HorizontalScaleSettings
	)
	for i, placement := range workload.Spec.Placements {
		merged, err := util.MergeScaleSettings(cmd, placement.ScaleSettings, min, max, cpuPercent, memoryPercent)
		if err != nil {
			return fmt.Errorf("placement %q: %w", placement.Name, err)
		}
		if i == 0 {
			first = merged
		}
		patch = append(patch, placementPatch(i, placement, merged)...)
	}

	if len(patch) == 0 {
		_, _ = fmt.Fprintf(out,
			"Workload %q already has %s across %d placement(s); nothing to change.\n",
			workloadName, util.FormatScaleSettings(first), len(workload.Spec.Placements),
		)
		return nil
	}

	data, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("encoding patch: %w", err)
	}
	if err := c.Patch(ctx, &workload, client.RawPatch(types.JSONPatchType, data)); err != nil {
		return fmt.Errorf("updating workload: %w", err)
	}

	_, _ = fmt.Fprintf(out,
		"Scaled workload %q — %s across %d placement(s).\nRun 'datumctl compute rollout %s' to watch progress.\n",
		workloadName, util.FormatScaleSettings(first), len(workload.Spec.Placements), workloadName,
	)

	return nil
}

// patchOperation is one RFC 6902 JSON patch operation.
type patchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// placementPatch returns the operations that turn the scale settings of the
// placement at index into want: one per field that changes, after a test of
// the placement's name so the patch fails rather than scale another placement
// if the placements were reordered since they were read. It returns nothing
// when no field changes.
func placementPatch(index int, placement computev1alpha.WorkloadPlacement, want computev1alpha.HorizontalScaleSettings) []patchOperation {
	have := placement.ScaleSettings
	base := fmt.Sprintf("/spec/placements/%d/scaleSettings/", index)

	var ops []patchOperation
	if have.MinReplicas != want.MinReplicas {
		ops = append(ops, patchOperation{Op: "replace", Path: base + "minReplicas", Value: want.MinReplicas})
	}
	ops = appendFieldOp(ops, base+"maxReplicas", have.MaxReplicas != nil, want.MaxReplicas != nil,
		!equality.Semantic.DeepEqual(have.MaxReplicas, want.MaxReplicas), want.MaxReplicas)
	ops = appendFieldOp(ops, base+"metrics", len(have.Metrics) > 0, len(want.Metrics) > 0,
		!equality.Semantic.DeepEqual(have.Metrics, want.Metrics), want.Metrics)
	ops = appendFieldOp(ops, base+"instanceManagementPolicy", have.InstanceManagementPolicy != "", want.InstanceManagementPolicy != "",
		have.InstanceManagementPolicy != want.InstanceManagementPolicy, want.InstanceManagementPolicy)

	if len(ops) == 0 {
		return nil
	}

	test := patchOperation{Op: "test", Path: fmt.Sprintf("/spec/placements/%d/name", index), Value: placement.Name}
	return append([]patchOperation{test}, ops...)
}

// appendFieldOp appends the add, replace or remove of an optional field that
// is set when present, given whether it was and will be present and whether
// its value changes.
func appendFieldOp(ops []patchOperation, path string, had, has, changed bool, value any) []patchOperation {
	switch {
	case !had && has:
		return append(ops, patchOperation{Op: "add", Path: path, Value: value})
	case had && !has:
		return append(ops, patchOperation{Op: "remove", Path: path})
	case had && has && changed:
		return append(ops, patchOperation{Op: "replace", Path: path, Value: value})
	}
	return ops
}
