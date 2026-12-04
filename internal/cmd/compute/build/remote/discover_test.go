// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/cmd/compute/url"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
)

func registryObjects(workload, canonical string, port int32, hostnames ...string) []client.Object {
	w := &computev1alpha.Workload{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: workload, UID: types.UID("uid-" + workload)}}
	proxy := url.BuildHTTPProxy(w, "http", nil)
	proxy.Status.CanonicalHostname = canonical
	svc := url.BuildNetworkService(w, "http", port, false)
	inst := &computev1alpha.Instance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testDefault,
			Name:      workload + "-default-us-central-1-0",
			Labels:    map[string]string{computev1alpha.WorkloadNameLabel: workload},
		},
		Spec: computev1alpha.InstanceSpec{Location: &locationsv1alpha1.LocationReference{Name: testLocation}},
		Status: computev1alpha.InstanceStatus{DNS: []computev1alpha.InstanceDNSStatus{{
			Network:   networkingv1alpha.NetworkRef{Name: "backend"},
			Hostnames: hostnames,
		}}},
	}
	return []client.Object{proxy, svc, inst}
}

func discoveryClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&networkingv1alpha.HTTPProxy{}, &networkingv1alpha.NetworkService{}, &computev1alpha.Instance{}).
		WithObjects(objs...).Build()
}

func TestResolveTargetDiscoversPrivateName(t *testing.T) {
	c := discoveryClient(t, registryObjects("reg", "plenty-long-t6qw8.datumproxy.net", 5000, "reg-default-us-central-1-0.instances.datum.internal")...)

	got, err := ResolveTarget(context.Background(), c, "plenty-long-t6qw8.datumproxy.net/official/hello:v1", "")
	if err != nil {
		t.Fatalf("ResolveTarget: %v", err)
	}
	want := Target{
		PushRef:    testPushRef,
		PublicRepo: "plenty-long-t6qw8.datumproxy.net/official/hello",
		Network:    "backend",
		Location:   testLocation,
		Workload:   "reg",
	}
	if got != want {
		t.Errorf("target = %+v\nwant     %+v", got, want)
	}
}

func TestResolveTargetFindsTheRightWorkload(t *testing.T) {
	objs := append(registryObjects("other", "other-one.datumproxy.net", 8080, "other-default-us-central-1-0.instances.datum.internal"),
		registryObjects("reg", "reg-one.datumproxy.net", 5000, "reg-default-us-central-1-0.instances.datum.internal")...)
	c := discoveryClient(t, objs...)
	got, err := ResolveTarget(context.Background(), c, "REG-one.datumproxy.net/official/hello", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Workload != "reg" || !strings.HasPrefix(got.PushRef, "reg-default-us-central-1-0.instances.datum.internal:5000/official/hello:latest") {
		t.Errorf("target = %+v", got)
	}
}

func TestResolveTargetExplicitRegistry(t *testing.T) {
	got, err := ResolveTarget(context.Background(), discoveryClient(t), "x.datumproxy.net/official/hello:v2", "10.0.0.5:5000")
	if err != nil {
		t.Fatal(err)
	}
	if got.PushRef != "10.0.0.5:5000/official/hello:v2" || got.PublicRepo != "x.datumproxy.net/official/hello" {
		t.Errorf("target = %+v", got)
	}
}

func TestResolveTargetPrivateOutputIsUsedAsIs(t *testing.T) {
	out := testPushRef
	got, err := ResolveTarget(context.Background(), discoveryClient(t), out, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.PushRef != out {
		t.Errorf("PushRef = %q", got.PushRef)
	}
}

func TestResolveTargetNotAWorkload(t *testing.T) {
	_, err := ResolveTarget(context.Background(), discoveryClient(t), "ghcr.io/acme/api:v1", "")
	var nip *NotInProjectError
	if !errors.As(err, &nip) {
		t.Fatalf("err = %v, want *NotInProjectError", err)
	}
	if !strings.Contains(err.Error(), "--remote-registry") {
		t.Errorf("error should name the escape hatch: %v", err)
	}
}

func TestResolveTargetNoPrivateNameYet(t *testing.T) {
	c := discoveryClient(t, registryObjects("reg", "reg-one.datumproxy.net", 5000)...)
	_, err := ResolveTarget(context.Background(), c, "reg-one.datumproxy.net/official/hello:v1", "")
	if err == nil || !strings.Contains(err.Error(), "no instance with a published private name") {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveTargetRejectsDigest(t *testing.T) {
	_, err := ResolveTarget(context.Background(), discoveryClient(t), "x.datumproxy.net/official/hello@"+testDigest, "")
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("err = %v", err)
	}
}
