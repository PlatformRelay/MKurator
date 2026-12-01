package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	messagingv1beta1 "github.com/platformrelay/mkurator/api/v1beta1"
	"github.com/platformrelay/mkurator/internal/mqadmin"
	mqadmintest "github.com/platformrelay/mkurator/test/mocks/mqadmin"
)

var (
	unitScheme     *runtime.Scheme
	unitSchemeOnce sync.Once
)

func unitSchemeOrFatal(t *testing.T) *runtime.Scheme {
	t.Helper()
	unitSchemeOnce.Do(func() {
		s := runtime.NewScheme()
		if err := messagingv1beta1.AddToScheme(s); err != nil {
			t.Fatalf("AddToScheme: %v", err)
		}
		if err := messagingv1beta1.AddToScheme(s); err != nil {
			t.Fatalf("AddToScheme v1beta1: %v", err)
		}
		unitScheme = s
	})
	return unitScheme
}

func TestQueueReconciler_SyncedWithoutDefine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
			Attributes:    map[string]string{"maxdepth": "5000"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().GetQueue(mock.Anything, mock.Anything).Return(&mqadmin.QueueState{
		Attributes: map[string]string{"maxdepth": "5000"},
	}, nil)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	result, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	assertDriftResyncRequeue(t, result)

	updated := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if conditionStatus(updated.Status.Conditions, messagingv1beta1.ConditionSynced) != metav1.ConditionTrue {
		t.Fatalf("Synced = %v", updated.Status.Conditions)
	}
}

// TestQueueReconciler_IdempotentFinalizerNoStatusFlip reconciles an already-synced v1beta1 Queue
// that already carries the finalizer a second time and asserts the finalizer is not duplicated and
// the Synced condition / ObservedGeneration do not spuriously flip (8e-3 acceptance criterion 3).
func TestQueueReconciler_IdempotentFinalizerNoStatusFlip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Generation: 1,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
			Attributes:    map[string]string{"maxdepth": "5000"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().GetQueue(mock.Anything, mock.Anything).Return(&mqadmin.QueueState{
		Attributes: map[string]string{"maxdepth": "5000"},
	}, nil)
	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{Client: cl, Scheme: s, MQFactory: mockFactory}

	// First reconcile drives the Queue to synced (finalizer already present, no add needed).
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	first := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, first); err != nil {
		t.Fatal(err)
	}
	if conditionStatus(first.Status.Conditions, messagingv1beta1.ConditionSynced) != metav1.ConditionTrue {
		t.Fatalf("first Synced = %v", first.Status.Conditions)
	}
	firstSynced, _ := findCondition(first.Status.Conditions, messagingv1beta1.ConditionSynced)

	// Second reconcile of an already-synced Queue must be a no-op on finalizer + status.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	second := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, second); err != nil {
		t.Fatal(err)
	}
	if len(second.Finalizers) != 1 {
		t.Fatalf("finalizer duplicated/removed: %v", second.Finalizers)
	}
	if conditionStatus(second.Status.Conditions, messagingv1beta1.ConditionSynced) != metav1.ConditionTrue {
		t.Fatalf("second Synced flipped: %v", second.Status.Conditions)
	}
	if second.Status.ObservedGeneration != first.Status.ObservedGeneration {
		t.Fatalf("ObservedGeneration flipped: %d -> %d",
			first.Status.ObservedGeneration, second.Status.ObservedGeneration)
	}
	secondSynced, _ := findCondition(second.Status.Conditions, messagingv1beta1.ConditionSynced)
	if !secondSynced.LastTransitionTime.Equal(&firstSynced.LastTransitionTime) {
		t.Fatalf("Synced LastTransitionTime flipped: %v -> %v",
			firstSynced.LastTransitionTime, secondSynced.LastTransitionTime)
	}
}

func TestQueueReconciler_SetsDesiredMQSCInStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
			Attributes:    map[string]string{"maxdepth": "5000", "descr": "orders"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().GetQueue(mock.Anything, mock.Anything).Return(&mqadmin.QueueState{
		Attributes: map[string]string{"maxdepth": "5000", "descr": "orders"},
	}, nil)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	want := "DEFINE QLOCAL('APP.ORDERS') REPLACE DESCR('orders') MAXDEPTH(5000)"
	if updated.Status.DesiredMQSC != want {
		t.Fatalf("DesiredMQSC = %q, want %q", updated.Status.DesiredMQSC, want)
	}
}

func TestQueueReconciler_AddsFinalizer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: ns},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if len(updated.Finalizers) != 1 {
		t.Fatalf("finalizers = %v", updated.Finalizers)
	}
}

func TestQueueReconciler_DeletionDeleteFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	now := metav1.Now()
	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "orders",
			Namespace:         ns,
			Finalizers:        []string{messagingv1beta1.QueueFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().
		DeleteQueue(mock.Anything, mock.Anything).
		Return(&mqadmin.TerminalError{Message: "delete denied"})

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{Client: cl, Scheme: s, MQFactory: mockFactory}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if len(updated.Finalizers) == 0 {
		t.Fatal("finalizer should remain when delete fails")
	}
}

func TestQueueReconciler_Deletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	now := metav1.Now()
	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "orders",
			Namespace:         ns,
			Finalizers:        []string{messagingv1beta1.QueueFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().DeleteQueue(mock.Anything, mock.Anything).Return(nil)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &messagingv1beta1.Queue{}
	err := cl.Get(ctx, key, updated)
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Finalizers) != 0 {
		t.Fatalf("finalizers = %v", updated.Finalizers)
	}
}

func TestQueueReconciler_DeletionWhileSuspended(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	now := metav1.Now()
	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "orders",
			Namespace:         ns,
			Finalizers:        []string{messagingv1beta1.QueueFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
			Suspend:       true,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().DeleteQueue(mock.Anything, mock.Anything).Return(nil)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{Client: cl, Scheme: s, MQFactory: mockFactory}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &messagingv1beta1.Queue{}
	err := cl.Get(ctx, key, updated)
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Finalizers) != 0 {
		t.Fatalf("finalizers = %v", updated.Finalizers)
	}
}

func TestQueueReconciler_TransientError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().GetQueue(mock.Anything, mock.Anything).Return(nil, &mqadmin.TransientError{Message: "timeout"})

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	result, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("transient reconcile should requeue without error, got result=%+v err=%v", result, err)
	}
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("RequeueAfter = %v", result.RequeueAfter)
	}
}

// REQ-REL-2026-08 regression: a reconcile failing with a bare context.DeadlineExceeded
// (neither TransientError nor TerminalError) must schedule a retry — before the fix it
// returned (ctrl.Result{}, nil) and the CR stayed Synced=False forever with no requeue.
func TestQueueReconciler_UnclassifiedErrorSchedulesRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().GetQueue(mock.Anything, mock.Anything).Return(nil, context.DeadlineExceeded)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	result, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if result.RequeueAfter <= 0 && err == nil {
		t.Fatalf("unclassified error must schedule a retry: result=%+v err=%v", result, err)
	}
}

func TestQueueManagerConnectionReconciler_PingFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "qm1"}
	s := unitSchemeOrFatal(t)

	conn := &messagingv1beta1.QueueManagerConnection{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "qm1",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueManagerConnectionFinalizer},
		},
		Spec: messagingv1beta1.QueueManagerConnectionSpec{
			QueueManager: "QM1",
			Endpoint:     "https://mq.example:9443",
			CredentialsSecretRef: &messagingv1beta1.SecretReference{
				Name: "mq-credentials",
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(conn).
		WithObjects(conn).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().Ping(mock.Anything).Return(&mqadmin.TerminalError{Message: "auth failed"})

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueManagerConnectionReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &messagingv1beta1.QueueManagerConnection{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if conditionStatus(updated.Status.Conditions, messagingv1beta1.ConditionReady) != metav1.ConditionFalse {
		t.Fatalf("Ready = %v", updated.Status.Conditions)
	}
}

func TestQueueReconciler_UnsupportedType(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueType("model"),
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if conditionStatus(updated.Status.Conditions, messagingv1beta1.ConditionSynced) != metav1.ConditionFalse {
		t.Fatalf("Synced = %v", updated.Status.Conditions)
	}
	if updated.Status.DesiredMQSC != "" {
		t.Fatalf("DesiredMQSC should be empty on format error, got %q", updated.Status.DesiredMQSC)
	}
}

func TestQueueReconciler_DefineOnDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
			Attributes:    map[string]string{"maxdepth": "5000"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().GetQueue(mock.Anything, mock.Anything).Return(&mqadmin.QueueState{
		Attributes: map[string]string{"maxdepth": "1000"},
	}, nil)
	mockAdmin.EXPECT().DefineQueue(mock.Anything, mock.Anything).Return(nil)

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func TestQueueManagerConnectionReconciler_TransientPingFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "qm1"}
	s := unitSchemeOrFatal(t)

	conn := &messagingv1beta1.QueueManagerConnection{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "qm1",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueManagerConnectionFinalizer},
		},
		Spec: messagingv1beta1.QueueManagerConnectionSpec{
			QueueManager: "QM1",
			Endpoint:     "https://mq.example:9443",
			CredentialsSecretRef: &messagingv1beta1.SecretReference{
				Name: "mq-credentials",
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(conn).
		WithObjects(conn).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().Ping(mock.Anything).Return(&mqadmin.TransientError{Message: "timeout"})

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueManagerConnectionReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	result, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("transient reconcile should requeue without error, got result=%+v err=%v", result, err)
	}
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("RequeueAfter = %v", result.RequeueAfter)
	}
}

func TestQueueManagerConnectionReconciler_SteadyStateTransientPingPreservesReady(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "qm1"}
	s := unitSchemeOrFatal(t)

	conn := &messagingv1beta1.QueueManagerConnection{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "qm1",
			Namespace:  ns,
			Generation: 1,
			Finalizers: []string{messagingv1beta1.QueueManagerConnectionFinalizer},
		},
		Spec: messagingv1beta1.QueueManagerConnectionSpec{
			QueueManager: "QM1",
			Endpoint:     "https://mq.example:9443",
			CredentialsSecretRef: &messagingv1beta1.SecretReference{
				Name: "mq-credentials",
			},
		},
		Status: messagingv1beta1.QueueManagerConnectionStatus{
			ObservedGeneration: 1,
			Conditions: []metav1.Condition{{
				Type:               messagingv1beta1.ConditionReady,
				Status:             metav1.ConditionTrue,
				Reason:             messagingv1beta1.ReasonAvailable,
				LastTransitionTime: metav1.Now(),
			}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(conn).
		WithObjects(conn).
		Build()

	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().Ping(mock.Anything).Return(&mqadmin.TransientError{Message: "timeout"})

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)

	rec := &QueueManagerConnectionReconciler{
		Client:    cl,
		Scheme:    s,
		MQFactory: mockFactory,
	}

	result, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if result.RequeueAfter != TransientRequeueInterval() {
		t.Fatalf("RequeueAfter = %v", result.RequeueAfter)
	}

	updated := &messagingv1beta1.QueueManagerConnection{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if conditionStatus(updated.Status.Conditions, messagingv1beta1.ConditionReady) != metav1.ConditionTrue {
		t.Fatalf("Ready should stay True on transient ping, got %v", updated.Status.Conditions)
	}
}

func TestQueueReconciler_ReconcileNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := unitSchemeOrFatal(t)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	rec := &QueueReconciler{Client: cl, Scheme: s}
	result, err := rec.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "mkurator-system", Name: "missing"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	_ = result
}

func TestQueueManagerConnectionReconciler_ReconcileNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := unitSchemeOrFatal(t)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	rec := &QueueManagerConnectionReconciler{Client: cl, Scheme: s}
	result, err := rec.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "mkurator-system", Name: "missing"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	_ = result
}

func TestQueueReconciler_FirstPassAddsFinalizerWithoutSynced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)

	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: ns, Generation: 1},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS",
			Type:          messagingv1beta1.QueueTypeLocal,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(q, conn).
		WithObjects(conn, q).
		Build()

	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mqadmintest.NewMockAdmin(t), nil).Once()

	rec := &QueueReconciler{Client: cl, Scheme: s, MQFactory: mockFactory}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &messagingv1beta1.Queue{}
	if err := cl.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(updated, messagingv1beta1.QueueFinalizer) {
		t.Fatal("expected finalizer added")
	}
	if conditionStatus(updated.Status.Conditions, messagingv1beta1.ConditionSynced) != "" {
		t.Fatalf("expected empty Synced on first pass, got %v", updated.Status.Conditions)
	}
}

func readyConnForUnit(ns string) *messagingv1beta1.QueueManagerConnection {
	return &messagingv1beta1.QueueManagerConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "qm1", Namespace: ns},
		Spec: messagingv1beta1.QueueManagerConnectionSpec{
			QueueManager: "QM1",
			Endpoint:     "https://mq.example:9443",
			CredentialsSecretRef: &messagingv1beta1.SecretReference{
				Name: "mq-credentials",
			},
		},
		Status: messagingv1beta1.QueueManagerConnectionStatus{
			Conditions: []metav1.Condition{{
				Type:               messagingv1beta1.ConditionReady,
				Status:             metav1.ConditionTrue,
				Reason:             messagingv1beta1.ReasonAvailable,
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

func TestQueueReconciler_AdoptionConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)
	conn := readyConnForUnit(ns)
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orders",
			Namespace:  ns,
			Finalizers: []string{messagingv1beta1.QueueFinalizer},
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "qm1"},
			QueueName:     "APP.ORDERS", Type: messagingv1beta1.QueueTypeLocal,
			Attributes: map[string]string{"maxdepth": "5000"},
			WorkloadLifecyclePolicies: messagingv1beta1.WorkloadLifecyclePolicies{
				AdoptionPolicy: messagingv1beta1.AdoptionPolicyAdoptIfMatching,
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(q, conn).WithObjects(conn, q).Build()
	mockAdmin := mqadmintest.NewMockAdmin(t)
	mockAdmin.EXPECT().
		GetQueue(mock.Anything, mock.Anything).
		Return(&mqadmin.QueueState{Attributes: map[string]string{"maxdepth": "1000"}}, nil)
	mockFactory := mqadmintest.NewMockFactory(t)
	mockFactory.EXPECT().ForConnection(mock.Anything, mock.Anything).Return(mockAdmin, nil)
	rec := &QueueReconciler{Client: cl, Scheme: s, MQFactory: mockFactory}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &messagingv1beta1.Queue{}
	_ = cl.Get(ctx, key, updated)
	if conditionReason(
		updated.Status.Conditions,
		messagingv1beta1.ConditionSynced,
	) != messagingv1beta1.ReasonAdoptionConflict {
		t.Fatalf("reason = %q", conditionReason(updated.Status.Conditions, messagingv1beta1.ConditionSynced))
	}
}

func TestQueueReconciler_OrphanDeleteWithoutConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ns := "mkurator-system"
	key := types.NamespacedName{Namespace: ns, Name: "orders"}
	s := unitSchemeOrFatal(t)
	now := metav1.Now()
	q := &messagingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "orders",
			Namespace:         ns,
			Finalizers:        []string{messagingv1beta1.QueueFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: messagingv1beta1.QueueSpec{
			ConnectionRef: messagingv1beta1.LocalObjectReference{Name: "missing-qmc"},
			QueueName:     "APP.ORDERS", Type: messagingv1beta1.QueueTypeLocal,
			WorkloadLifecyclePolicies: messagingv1beta1.WorkloadLifecyclePolicies{
				DeletionPolicy: messagingv1beta1.DeletionPolicyOrphan,
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(q).WithObjects(q).Build()
	rec := &QueueReconciler{Client: cl, Scheme: s, MQFactory: mqadmintest.NewMockFactory(t)}
	result, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil || result != (ctrl.Result{}) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	updated := &messagingv1beta1.Queue{}
	_ = cl.Get(ctx, key, updated)
	if controllerutil.ContainsFinalizer(updated, messagingv1beta1.QueueFinalizer) {
		t.Fatal("finalizer should be removed")
	}
}
