// SPDX-License-Identifier: AGPL-3.0-only

package activitypolicy_test

import "testing"

// Numbers in these fixtures are float64, as the Activity service decodes the
// audit log's JSON.

const requestReceived = "2026-01-02T15:04:05.123456Z"

// storedWorkload is the web workload as the API server returns it after a
// write: one sandbox container and one placement, unless a test changes them.
func storedWorkload() map[string]any {
	return map[string]any{
		"apiVersion": "compute.datumapis.com/v1alpha",
		"kind":       "Workload",
		"metadata":   map[string]any{"name": "web", "namespace": "default"},
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{},
				"spec": map[string]any{
					"runtime": map[string]any{
						"resources": map[string]any{"instanceType": "datumcloud/d1-standard-2"},
						"sandbox": map[string]any{
							"containers": []any{
								map[string]any{"name": "app", "image": "ghcr.io/example/web:v2"},
							},
						},
					},
				},
			},
			"placements": []any{
				map[string]any{
					"name":          "default",
					"locations":     []any{map[string]any{"name": "us-east-1"}},
					"scaleSettings": map[string]any{"minReplicas": float64(2)},
				},
			},
		},
		"status": map[string]any{
			"placements": []any{
				map[string]any{"name": "default", "locations": []any{map[string]any{"name": "us-east-1"}}},
			},
		},
	}
}

func spec(object map[string]any) map[string]any { return object["spec"].(map[string]any) }

func placements(object map[string]any) []any { return spec(object)["placements"].([]any) }

func containers(object map[string]any) []any {
	tpl := spec(object)["template"].(map[string]any)["spec"].(map[string]any)
	return tpl["runtime"].(map[string]any)["sandbox"].(map[string]any)["containers"].([]any)
}

// workloadWrite is a successful write by alice whose result is stored.
func workloadWrite(verb string, request any, stored map[string]any) map[string]any {
	audit := workloadAudit(verb, "alice@example.com", 200, "")
	audit["requestObject"] = request
	audit["responseObject"] = stored
	audit["requestReceivedTimestamp"] = requestReceived
	return audit
}

func op(operation, path string, value any) map[string]any {
	o := map[string]any{"op": operation, "path": path}
	if value != nil {
		o["value"] = value
	}
	return o
}

const (
	containerEnv     = "/spec/template/spec/runtime/sandbox/containers/0/env"
	secondImage      = "/spec/template/spec/runtime/sandbox/containers/1/image"
	instanceTypePath = "/spec/template/spec/runtime/resources/instanceType"
	minReplicasPath  = "/spec/placements/0/scaleSettings/minReplicas"
)

func TestWorkloadUpdatesNameTheChange(t *testing.T) {
	const containerImage = "/spec/template/spec/runtime/sandbox/containers/0/image"

	twoContainers := storedWorkload()
	runtime := spec(twoContainers)["template"].(map[string]any)["spec"].(map[string]any)["runtime"].(map[string]any)
	runtime["sandbox"].(map[string]any)["containers"] = []any{
		map[string]any{"name": "app", "image": "ghcr.io/example/web:v2"},
		map[string]any{"name": "proxy", "image": "ghcr.io/example/proxy:v9"},
	}
	oneReplica := storedWorkload()
	placements(oneReplica)[0].(map[string]any)["scaleSettings"] = map[string]any{"minReplicas": float64(1)}
	autoscaled := storedWorkload()
	placements(autoscaled)[0].(map[string]any)["scaleSettings"] = map[string]any{
		"minReplicas": float64(2), "maxReplicas": float64(5),
	}
	fixedMax := storedWorkload()
	placements(fixedMax)[0].(map[string]any)["scaleSettings"] = map[string]any{
		"minReplicas": float64(3), "maxReplicas": float64(3),
	}
	twoPlacements := storedWorkload()
	spec(twoPlacements)["placements"] = append(placements(twoPlacements), map[string]any{
		"name":          "eu",
		"locations":     []any{map[string]any{"name": "eu-west-1"}},
		"scaleSettings": map[string]any{"minReplicas": float64(4)},
	})

	for name, tc := range map[string]struct {
		audit map[string]any
		want  string
	}{
		// datumctl patch --type json, as seen on staging.
		"json patch adding env vars": {
			workloadWrite("patch", jsonPatch(op("add", containerEnv,
				[]any{map[string]any{"name": "GREETING", "value": "hello"}})), storedWorkload()),
			"alice@example.com updated the environment variables of workload web",
		},
		"json patch removing an env var": {
			workloadWrite("patch", jsonPatch(op("remove", containerEnv+"/1", nil)), storedWorkload()),
			"alice@example.com updated the environment variables of workload web",
		},
		"json patch of envFrom": {
			workloadWrite("patch", jsonPatch(op("add", "/spec/template/spec/runtime/sandbox/containers/0/envFrom",
				[]any{map[string]any{"secretRef": map[string]any{"name": "db"}}})), storedWorkload()),
			"alice@example.com updated the environment variables of workload web",
		},
		// curl with a JSON patch, as seen on staging.
		"json patch of min replicas": {
			workloadWrite("patch", jsonPatch(op("replace", minReplicasPath, float64(2))), storedWorkload()),
			"alice@example.com scaled workload web to 2 replicas in placement default",
		},
		"json patch to one replica": {
			workloadWrite("patch", jsonPatch(op("replace", minReplicasPath, float64(1))), oneReplica),
			"alice@example.com scaled workload web to 1 replica in placement default",
		},
		"json patch of max replicas": {
			workloadWrite("patch", jsonPatch(op("add", "/spec/placements/0/scaleSettings/maxReplicas", float64(5))),
				autoscaled),
			"alice@example.com scaled workload web to between 2 and 5 replicas in placement default",
		},
		"json patch of equal min and max": {
			workloadWrite("patch", jsonPatch(
				op("replace", minReplicasPath, float64(3)),
				op("replace", "/spec/placements/0/scaleSettings/maxReplicas", float64(3)),
			), fixedMax),
			"alice@example.com scaled workload web to 3 replicas in placement default",
		},
		"json patch of the second placement": {
			workloadWrite("patch", jsonPatch(op("replace", "/spec/placements/1/scaleSettings/minReplicas", float64(4))),
				twoPlacements),
			"alice@example.com scaled workload web to 4 replicas in placement eu",
		},
		"json patch scaling two placements": {
			workloadWrite("patch", jsonPatch(
				op("replace", minReplicasPath, float64(2)),
				op("replace", "/spec/placements/1/scaleSettings/minReplicas", float64(4)),
			), twoPlacements),
			"alice@example.com scaled workload web",
		},
		"json patch of the image": {
			workloadWrite("patch", jsonPatch(op("replace", containerImage, "ghcr.io/example/web:v2")), storedWorkload()),
			"alice@example.com changed the image of workload web to ghcr.io/example/web:v2",
		},
		"json patch of one of two images": {
			workloadWrite("patch", jsonPatch(op("replace", secondImage, "ghcr.io/example/proxy:v9")), twoContainers),
			"alice@example.com changed the image of container proxy in workload web to ghcr.io/example/proxy:v9",
		},
		"json patch of two images": {
			workloadWrite("patch", jsonPatch(
				op("replace", containerImage, "ghcr.io/example/web:v2"),
				op("replace", secondImage, "ghcr.io/example/proxy:v9"),
			), twoContainers),
			"alice@example.com changed the images of workload web",
		},
		"json patch of the image with a test op and a label": {
			workloadWrite("patch", jsonPatch(
				op("test", "/metadata/resourceVersion", "41"),
				op("add", "/metadata/labels/tier", "web"),
				op("replace", containerImage, "ghcr.io/example/web:v2"),
			), storedWorkload()),
			"alice@example.com changed the image of workload web to ghcr.io/example/web:v2",
		},
		"json patch of the instance type": {
			workloadWrite("patch", jsonPatch(op("replace", instanceTypePath, "datumcloud/d1-standard-2")),
				storedWorkload()),
			"alice@example.com changed the instance type of workload web to datumcloud/d1-standard-2",
		},
		"merge patch of the instance type": {
			workloadWrite("patch", map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"runtime": map[string]any{"resources": map[string]any{"instanceType": "datumcloud/d1-standard-2"}},
			}}}}, storedWorkload()),
			"alice@example.com changed the instance type of workload web to datumcloud/d1-standard-2",
		},
		"json patch adding a placement": {
			workloadWrite("patch", jsonPatch(op("add", "/spec/placements/-", map[string]any{
				"name":          "eu",
				"locations":     []any{map[string]any{"name": "eu-west-1"}},
				"scaleSettings": map[string]any{"minReplicas": float64(1)},
			})), twoPlacements),
			"alice@example.com added placement eu to workload web",
		},
		"json patch removing a placement": {
			workloadWrite("patch", jsonPatch(op("remove", "/spec/placements/1", nil)), storedWorkload()),
			"alice@example.com removed a placement from workload web",
		},
		"json patch removing two placements": {
			workloadWrite("patch", jsonPatch(
				op("remove", "/spec/placements/2", nil),
				op("remove", "/spec/placements/1", nil),
			), storedWorkload()),
			"alice@example.com removed 2 placements from workload web",
		},
		"json patch of a placement's locations": {
			workloadWrite("patch", jsonPatch(op("add", "/spec/placements/0/locations/-",
				map[string]any{"name": "us-west-1"})), storedWorkload()),
			"alice@example.com changed the locations of workload web",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, summary := summarize(t, loadPolicy(t, workloadPolicy), tc.audit)
			if summary != tc.want {
				t.Fatalf("summary = %q, want %q", summary, tc.want)
			}
		})
	}
}

func TestWorkloadRestarts(t *testing.T) {
	const restartedAt = "compute.datumapis.com/restartedAt"

	restarted := func(at string) map[string]any {
		w := storedWorkload()
		spec(w)["template"].(map[string]any)["metadata"] = map[string]any{
			"annotations": map[string]any{restartedAt: at},
		}
		return w
	}
	locationRestart := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		"location-restart.compute.datumapis.com/us-east-1": "2026-01-02T15:04:05Z",
	}}}
	unknownLocationRestart := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		"location-restart.compute.datumapis.com/ap-south-1": "2026-01-02T15:04:05Z",
	}}}

	for name, tc := range map[string]struct {
		audit map[string]any
		want  string
	}{
		// datumctl compute restart sends the whole workload.
		"full update setting restartedAt now": {
			workloadWrite("update", restarted("2026-01-02T15:04:04Z"), restarted("2026-01-02T15:04:04Z")),
			"alice@example.com restarted workload web",
		},
		"full update with a client clock slightly ahead": {
			workloadWrite("update", restarted("2026-01-02T15:04:20+00:00"), restarted("2026-01-02T15:04:20+00:00")),
			"alice@example.com restarted workload web",
		},
		"json patch of restartedAt": {
			workloadWrite("patch", jsonPatch(op("add",
				"/spec/template/metadata/annotations/compute.datumapis.com~1restartedAt", "2026-01-02T15:04:04Z")),
				restarted("2026-01-02T15:04:04Z")),
			"alice@example.com restarted workload web",
		},
		"json patch adding the template annotations": {
			workloadWrite("patch", jsonPatch(op("add", "/spec/template/metadata/annotations",
				map[string]any{restartedAt: "2026-01-02T15:04:04Z"})),
				restarted("2026-01-02T15:04:04Z")),
			"alice@example.com restarted workload web",
		},
		"merge patch of restartedAt": {
			workloadWrite("patch", map[string]any{"spec": map[string]any{"template": map[string]any{
				"metadata": map[string]any{"annotations": map[string]any{restartedAt: "2026-01-02T15:04:04Z"}},
			}}}, restarted("2026-01-02T15:04:04Z")),
			"alice@example.com restarted workload web",
		},
		// datumctl compute restart --location sends a merge patch.
		"location restart": {
			workloadWrite("patch", locationRestart, storedWorkload()),
			"alice@example.com restarted workload web in us-east-1",
		},
		"location restart by json patch": {
			workloadWrite("patch", jsonPatch(op("add",
				"/metadata/annotations/location-restart.compute.datumapis.com~1us-east-1", "2026-01-02T15:04:05Z")),
				storedWorkload()),
			"alice@example.com restarted workload web in us-east-1",
		},
		"location restart of a location the workload does not report": {
			workloadWrite("patch", unknownLocationRestart, storedWorkload()),
			"alice@example.com restarted workload web in one of its locations",
		},
		// Any later whole-object update still carries the earlier restart.
		"full update with an old restartedAt": {
			workloadWrite("update", restarted("2025-12-30T09:00:00Z"), restarted("2025-12-30T09:00:00Z")),
			"alice@example.com updated workload web",
		},
		"full update with a restartedAt that is not a time": {
			workloadWrite("update", restarted("now"), restarted("now")),
			"alice@example.com updated workload web",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, summary := summarize(t, loadPolicy(t, workloadPolicy), tc.audit)
			if summary != tc.want {
				t.Fatalf("summary = %q, want %q", summary, tc.want)
			}
		})
	}
}

// What a request does not show falls back to the generic summary: whole-object
// updates, merge patches that replace a list, and changes of several kinds.
func TestWorkloadUpdatesThatCannotBeToldApart(t *testing.T) {
	const containerImage = "/spec/template/spec/runtime/sandbox/containers/0/image"
	full := storedWorkload()

	for name, audit := range map[string]map[string]any{
		// datumctl compute deploy sends the whole workload.
		"full update": workloadWrite("update", full, full),
		"merge patch replacing the placements": workloadWrite("patch", map[string]any{"spec": map[string]any{
			"placements": spec(full)["placements"],
		}}, full),
		"merge patch replacing the containers": workloadWrite("patch", map[string]any{
			"spec": map[string]any{"template": map[string]any{
				"spec": map[string]any{"runtime": map[string]any{"sandbox": map[string]any{
					"containers": containers(full),
				}}},
			}},
		}, full),
		"merge patch of the instance type and the containers": workloadWrite("patch", map[string]any{
			"spec": map[string]any{"template": map[string]any{
				"spec": map[string]any{"runtime": map[string]any{
					"resources": map[string]any{"instanceType": "datumcloud/d1-standard-2"},
					"sandbox":   map[string]any{"containers": containers(full)},
				}},
			}},
		}, full),
		"merge patch of restartedAt and the image": workloadWrite("patch", map[string]any{
			"spec": map[string]any{"template": map[string]any{
				"metadata": map[string]any{"annotations": map[string]any{
					"compute.datumapis.com/restartedAt": "2026-01-02T15:04:04Z",
				}},
				"spec": map[string]any{"runtime": map[string]any{"sandbox": map[string]any{
					"containers": containers(full),
				}}},
			}},
		}, full),
		"json patch of the image and env": workloadWrite("patch", jsonPatch(
			op("replace", containerImage, "ghcr.io/example/web:v2"),
			op("add", containerEnv, []any{}),
		), full),
		"json patch of scale and image": workloadWrite("patch", jsonPatch(
			op("replace", minReplicasPath, float64(2)),
			op("replace", containerImage, "ghcr.io/example/web:v2"),
		), full),
		"json patch removing the image":       workloadWrite("patch", jsonPatch(op("remove", containerImage, nil)), full),
		"json patch replacing the whole spec": workloadWrite("patch", jsonPatch(op("replace", "/spec", spec(full))), full),
		"json patch of scale metrics": workloadWrite("patch", jsonPatch(
			op("add", "/spec/placements/0/scaleSettings/metrics", []any{}),
		), full),
		"json patch moving an env var into the image": workloadWrite("patch", jsonPatch(map[string]any{
			"op": "move", "from": containerEnv + "/0/value", "path": containerImage,
		}), full),
	} {
		t.Run(name, func(t *testing.T) {
			rule, summary := summarize(t, loadPolicy(t, workloadPolicy), audit)
			if want := "alice@example.com updated workload web"; summary != want {
				t.Fatalf("rule %s: summary = %q, want %q", rule, summary, want)
			}
		})
	}
}

func TestWorkloadUpdateNoiseIsNotRecorded(t *testing.T) {
	envPatch := jsonPatch(op("add", containerEnv,
		[]any{map[string]any{"name": "GREETING", "value": "hello"}}))
	scalePatch := jsonPatch(op("replace", "/spec/placements/0/scaleSettings/minReplicas", float64(2)))
	locationRestart := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		"location-restart.compute.datumapis.com/us-east-1": "2026-01-02T15:04:05Z",
	}}}

	byCompute := func(verb string, request any) map[string]any {
		audit := workloadWrite(verb, request, storedWorkload())
		audit["user"] = map[string]any{"username": "system:control@compute.datumapis.com"}
		return audit
	}
	dryRun := func(verb string, request any) map[string]any {
		audit := workloadWrite(verb, request, storedWorkload())
		audit["requestURI"] = "/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads/web" +
			"?dryRun=All&fieldManager=kubectl-patch"
		return audit
	}
	refused := func(verb string, request any) map[string]any {
		audit := workloadWrite(verb, request, storedWorkload())
		audit["responseStatus"] = map[string]any{"code": float64(422)}
		return audit
	}

	testEnv := workloadWrite("patch", jsonPatch(op("test", containerEnv+"/0/name", "GREETING")), storedWorkload())
	teamAnnotation := workloadWrite("patch", map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{"team": "web"}},
	}, storedWorkload())
	locationUpdate := workloadWrite("update", map[string]any{"metadata": locationRestart["metadata"]}, storedWorkload())

	for name, audit := range map[string]map[string]any{
		"env json patch by compute":         byCompute("patch", envPatch),
		"scale json patch by compute":       byCompute("patch", scalePatch),
		"location restart by compute":       byCompute("patch", locationRestart),
		"dry-run env json patch":            dryRun("patch", envPatch),
		"dry-run scale json patch":          dryRun("patch", scalePatch),
		"dry-run location restart":          dryRun("patch", locationRestart),
		"dry-run full update":               dryRun("update", storedWorkload()),
		"refused scale json patch":          refused("patch", scalePatch),
		"refused location restart":          refused("patch", locationRestart),
		"json patch test of an env var":     testEnv,
		"other annotation merge patch":      teamAnnotation,
		"location restart in a full update": locationUpdate,
	} {
		t.Run(name, func(t *testing.T) {
			if rule, summary := summarize(t, loadPolicy(t, workloadPolicy), audit); rule != "" {
				t.Fatalf("rule %s recorded %q", rule, summary)
			}
		})
	}
}

// datumctl compute scale sends a JSON patch with, for each placement whose
// scale settings change, a test of the placement's name and then one operation
// per field that changes.
func TestWorkloadScaleByDatumctl(t *testing.T) {
	const (
		dfwMin = "/spec/placements/0/scaleSettings/minReplicas"
		dfwMax = "/spec/placements/0/scaleSettings/maxReplicas"
		dfwCPU = "/spec/placements/0/scaleSettings/metrics"
		amsMin = "/spec/placements/1/scaleSettings/minReplicas"
		amsCPU = "/spec/placements/1/scaleSettings/metrics"
	)
	cpuAt := func(percent float64) []any {
		return []any{map[string]any{"resource": map[string]any{
			"name": "cpu", "target": map[string]any{"averageUtilization": percent},
		}}}
	}
	// withPlacements is the stored workload with the given name/scaleSettings
	// pairs as its placements.
	withPlacements := func(pairs ...any) map[string]any {
		w := storedWorkload()
		var ps []any
		for i := 0; i < len(pairs); i += 2 {
			ps = append(ps, map[string]any{
				"name":          pairs[i],
				"locations":     []any{map[string]any{"name": pairs[i]}},
				"scaleSettings": pairs[i+1],
			})
		}
		spec(w)["placements"] = ps
		return w
	}
	settings := func(min float64, rest ...any) map[string]any {
		s := map[string]any{"minReplicas": min, "instanceManagementPolicy": "OrderedReady"}
		if len(rest) > 0 {
			s["maxReplicas"] = rest[0]
			s["metrics"] = rest[1]
		}
		return s
	}

	for name, tc := range map[string]struct {
		audit map[string]any
		want  string
	}{
		"scale --min=2 of a single placement": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwMin, float64(2)),
			), withPlacements("dfw", settings(2))),
			"alice@example.com scaled workload web to 2 replicas in placement dfw",
		},
		"scale --min=1 of a single placement": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwMin, float64(1)),
			), withPlacements("dfw", settings(1))),
			"alice@example.com scaled workload web to 1 replica in placement dfw",
		},
		"scale --min=2 where only the second placement changes": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/1/name", "ams"),
				op("replace", amsMin, float64(2)),
			), withPlacements("dfw", settings(2), "ams", settings(2))),
			"alice@example.com scaled workload web to 2 replicas in placement ams",
		},
		"scale --min=2 of several placements": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwMin, float64(2)),
				op("test", "/spec/placements/1/name", "ams"),
				op("replace", amsMin, float64(2)),
			), withPlacements("dfw", settings(2), "ams", settings(2))),
			"alice@example.com scaled workload web",
		},
		"scale --max=10 --cpu-percent=70 enabling autoscaling": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("add", dfwMax, float64(10)),
				op("add", dfwCPU, cpuAt(70)),
			), withPlacements("dfw", settings(2, float64(10), cpuAt(70)))),
			"alice@example.com scaled workload web to between 2 and 10 replicas in placement dfw",
		},
		"scale --max=0 disabling autoscaling": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("remove", dfwMax, nil),
				op("remove", dfwCPU, nil),
			), withPlacements("dfw", settings(2))),
			"alice@example.com scaled workload web to 2 replicas in placement dfw",
		},
		"scale --max=8 --cpu-percent=50 of an autoscaled placement": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwMax, float64(8)),
				op("replace", dfwCPU, cpuAt(50)),
			), withPlacements("dfw", settings(2, float64(8), cpuAt(50)))),
			"alice@example.com scaled workload web to between 2 and 8 replicas in placement dfw",
		},
		// The second placement's replica count changes; the first only gains
		// the metric, so the change spans placements.
		"scale --min=2 --max=10 --cpu-percent=70 changing one placement's metrics only": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwCPU, cpuAt(70)),
				op("test", "/spec/placements/1/name", "ams"),
				op("replace", amsMin, float64(2)),
				op("replace", amsCPU, cpuAt(70)),
			), withPlacements("dfw", settings(2, float64(10), cpuAt(70)), "ams", settings(2, float64(10), cpuAt(70)))),
			"alice@example.com scaled workload web",
		},
		// A change of the autoscaling target alone does not scale anything.
		"scale --cpu-percent=50": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwCPU, cpuAt(50)),
			), withPlacements("dfw", settings(2, float64(5), cpuAt(50)))),
			"alice@example.com updated workload web",
		},
		"scale --cpu-percent=50 of several placements": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwCPU, cpuAt(50)),
				op("test", "/spec/placements/1/name", "ams"),
				op("replace", amsCPU, cpuAt(50)),
			), withPlacements("dfw", settings(2, float64(5), cpuAt(50)), "ams", settings(2, float64(5), cpuAt(50)))),
			"alice@example.com updated workload web",
		},
		// The instance management policy is not part of scaling.
		"min replicas with the instance management policy": {
			workloadWrite("patch", jsonPatch(
				op("test", "/spec/placements/0/name", "dfw"),
				op("replace", dfwMin, float64(2)),
				op("add", "/spec/placements/0/scaleSettings/instanceManagementPolicy", "OrderedReady"),
			), withPlacements("dfw", settings(2))),
			"alice@example.com updated workload web",
		},
	} {
		t.Run(name, func(t *testing.T) {
			rule, summary := summarize(t, loadPolicy(t, workloadPolicy), tc.audit)
			if summary != tc.want {
				t.Fatalf("rule %s: summary = %q, want %q", rule, summary, tc.want)
			}
		})
	}
}
