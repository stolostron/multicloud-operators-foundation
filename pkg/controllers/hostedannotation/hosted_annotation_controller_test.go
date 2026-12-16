package hostedannotation

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	apiconstants "github.com/stolostron/cluster-lifecycle-api/constants"
	"github.com/stolostron/multicloud-operators-foundation/pkg/addon"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	addonapiv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	testAddOnName   = "test-addon"
	testClusterName = "cluster1"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clusterv1.Install(s); err != nil {
		t.Fatal(err)
	}
	if err := addonapiv1alpha1.Install(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newTestReconciler(t *testing.T, funcs *interceptor.Funcs, existingObjs ...client.Object) *Reconciler {
	t.Helper()
	s := newTestScheme(t)
	builder := fake.NewClientBuilder().WithScheme(s).WithObjects(existingObjs...)
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	return &Reconciler{
		client:     builder.Build(),
		scheme:     s,
		addOnNames: sets.New[string](testAddOnName),
	}
}

func newManagedCluster(annotations map[string]string) *clusterv1.ManagedCluster {
	return &clusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testClusterName,
			Annotations: annotations,
		},
	}
}

func newHostedManagedCluster(hostingClusterName string) *clusterv1.ManagedCluster {
	return newManagedCluster(map[string]string{
		apiconstants.AnnotationKlusterletDeployMode:         "Hosted",
		apiconstants.AnnotationKlusterletHostingClusterName: hostingClusterName,
		addon.AnnotationEnableHostedModeAddons:              "true",
	})
}

func newManagedClusterAddOn(addOnName string, annotations map[string]string) *addonapiv1alpha1.ManagedClusterAddOn {
	return &addonapiv1alpha1.ManagedClusterAddOn{
		ObjectMeta: metav1.ObjectMeta{
			Name:        addOnName,
			Namespace:   testClusterName,
			Annotations: annotations,
		},
	}
}

func TestReconcile(t *testing.T) {
	tests := []struct {
		name                string
		existingCluster     *clusterv1.ManagedCluster
		existingAddOn       *addonapiv1alpha1.ManagedClusterAddOn
		expectedAnnotations map[string]string
		expectUpdate        bool
	}{
		{
			name: "no cluster",
		},
		{
			name:            "no addon",
			existingCluster: newHostedManagedCluster("local-cluster"),
		},
		{
			name:                "cluster in default mode",
			existingCluster:     newManagedCluster(nil),
			existingAddOn:       newManagedClusterAddOn(testAddOnName, nil),
			expectedAnnotations: nil,
		},
		{
			name: "hosted mode addons are not enabled",
			existingCluster: newManagedCluster(map[string]string{
				apiconstants.AnnotationKlusterletDeployMode:         "Hosted",
				apiconstants.AnnotationKlusterletHostingClusterName: "local-cluster",
			}),
			existingAddOn:       newManagedClusterAddOn(testAddOnName, nil),
			expectedAnnotations: nil,
		},
		{
			name:            "add annotation",
			existingCluster: newHostedManagedCluster("local-cluster"),
			existingAddOn:   newManagedClusterAddOn(testAddOnName, nil),
			expectedAnnotations: map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "local-cluster",
			},
			expectUpdate: true,
		},
		{
			name:            "no update when the annotation is in sync",
			existingCluster: newHostedManagedCluster("local-cluster"),
			existingAddOn: newManagedClusterAddOn(testAddOnName, map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "local-cluster",
				"foo": "bar",
			}),
			expectedAnnotations: map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "local-cluster",
				"foo": "bar",
			},
		},
		{
			name:            "update annotation when the hosting cluster changes",
			existingCluster: newHostedManagedCluster("hosting-cluster-2"),
			existingAddOn: newManagedClusterAddOn(testAddOnName, map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "hosting-cluster-1",
				"foo": "bar",
			}),
			expectedAnnotations: map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "hosting-cluster-2",
				"foo": "bar",
			},
			expectUpdate: true,
		},
		{
			name:            "update empty annotation",
			existingCluster: newHostedManagedCluster("local-cluster"),
			existingAddOn: newManagedClusterAddOn(testAddOnName, map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "",
			}),
			expectedAnnotations: map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "local-cluster",
			},
			expectUpdate: true,
		},
		{
			name:            "keep annotation when the cluster does not run hosted mode addons",
			existingCluster: newManagedCluster(nil),
			existingAddOn: newManagedClusterAddOn(testAddOnName, map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "local-cluster",
			}),
			expectedAnnotations: map[string]string{
				addonapiv1alpha1.HostingClusterNameAnnotationKey: "local-cluster",
			},
		},
		{
			name:                "ignore other addons",
			existingCluster:     newHostedManagedCluster("local-cluster"),
			existingAddOn:       newManagedClusterAddOn("other-addon", nil),
			expectedAnnotations: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.TODO()
			existingObjs := []client.Object{}
			if test.existingCluster != nil {
				existingObjs = append(existingObjs, test.existingCluster)
			}
			if test.existingAddOn != nil {
				existingObjs = append(existingObjs, test.existingAddOn)
			}

			updated := false
			funcs := &interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					updated = true
					return c.Update(ctx, obj, opts...)
				},
			}

			r := newTestReconciler(t, funcs, existingObjs...)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: testClusterName}})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if updated != test.expectUpdate {
				t.Errorf("expect update %v, but got %v", test.expectUpdate, updated)
			}

			if test.existingAddOn == nil {
				return
			}

			addOn := &addonapiv1alpha1.ManagedClusterAddOn{}
			if err := r.client.Get(ctx, client.ObjectKeyFromObject(test.existingAddOn), addOn); err != nil {
				t.Fatal(err)
			}
			if len(addOn.Annotations) == 0 && len(test.expectedAnnotations) == 0 {
				return
			}
			if !reflect.DeepEqual(addOn.Annotations, test.expectedAnnotations) {
				t.Errorf("expect annotations %v, but got %v", test.expectedAnnotations, addOn.Annotations)
			}
		})
	}
}

func TestReconcileReturnsAddOnGetError(t *testing.T) {
	ctx := context.TODO()
	getErr := fmt.Errorf("cache is not synced")
	updated := false
	funcs := &interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*addonapiv1alpha1.ManagedClusterAddOn); ok {
				return getErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updated = true
			return c.Update(ctx, obj, opts...)
		},
	}

	r := newTestReconciler(t, funcs,
		newHostedManagedCluster("local-cluster"),
		newManagedClusterAddOn(testAddOnName, nil),
	)
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: testClusterName}})
	if err == nil || err.Error() != getErr.Error() {
		t.Errorf("expect error %v, but got %v", getErr, err)
	}
	if updated {
		t.Errorf("expect no update when the addon cannot be read")
	}
}

func TestFilterAddOn(t *testing.T) {
	r := &Reconciler{addOnNames: sets.New[string](testAddOnName)}

	if r.filterAddOn(nil) {
		t.Errorf("expect nil addon to be filtered out")
	}
	if !r.filterAddOn(newManagedClusterAddOn(testAddOnName, nil)) {
		t.Errorf("expect addon %s to be handled", testAddOnName)
	}
	if r.filterAddOn(newManagedClusterAddOn("other-addon", nil)) {
		t.Errorf("expect other addons to be filtered out")
	}
}
