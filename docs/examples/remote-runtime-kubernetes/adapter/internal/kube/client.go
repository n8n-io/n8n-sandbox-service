// The calls to the Kubernetes API, with the dynamic client. No generated client
// is needed for the Sandbox custom resource.

package kube

import (
	"context"
	"errors"
	"fmt"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// The network policies of the namespace that every sandbox needs. GetInfo
// reports healthy only when they exist: without them a sandbox has open egress
// and an open daemon port until its own policy exists.
const (
	DefaultDenyEgressPolicy = "sandbox-default-deny-egress"
	IngressFromRunnerPolicy = "sandbox-ingress-from-runner"
)

var networkPolicyResource = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}

// ErrNotFound means the Sandbox does not exist.
var ErrNotFound = errors.New("sandbox not found")

// Client works on the Sandboxes of one namespace.
type Client struct {
	dynamic      dynamic.Interface
	namespace    string
	pollInterval time.Duration
}

// NewClient returns a client for namespace. Wait and WaitGone look at a
// Sandbox every pollInterval.
func NewClient(dynamicClient dynamic.Interface, namespace string, pollInterval time.Duration) *Client {
	return &Client{dynamic: dynamicClient, namespace: namespace, pollInterval: pollInterval}
}

func (client *Client) sandboxes() dynamic.ResourceInterface {
	return client.dynamic.Resource(SandboxResource).Namespace(client.namespace)
}

func (client *Client) networkPolicies() dynamic.ResourceInterface {
	return client.dynamic.Resource(networkPolicyResource).Namespace(client.namespace)
}

// GetSandbox returns ErrNotFound for a Sandbox that does not exist.
func (client *Client) GetSandbox(ctx context.Context, name string) (*Sandbox, error) {
	object, err := client.sandboxes().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return sandboxFromUnstructured(object)
}

// CreateSandbox returns the Sandbox as the API server stored it.
func (client *Client) CreateSandbox(ctx context.Context, sandbox *Sandbox) (*Sandbox, error) {
	object, err := sandbox.toUnstructured()
	if err != nil {
		return nil, err
	}
	created, err := client.sandboxes().Create(ctx, object, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	return sandboxFromUnstructured(created)
}

// CreateNetworkPolicy leaves a policy that exists as it is.
func (client *Client) CreateNetworkPolicy(ctx context.Context, policy *networkingv1.NetworkPolicy) error {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(policy)
	if err != nil {
		return err
	}
	_, err = client.networkPolicies().Create(ctx, &unstructured.Unstructured{Object: content}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// PatchSandbox merges patch, a JSON merge patch, into the Sandbox.
func (client *Client) PatchSandbox(ctx context.Context, name, patch string) error {
	_, err := client.sandboxes().Patch(ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	return err
}

// DeleteSandbox succeeds for a Sandbox that does not exist. The controller
// deletes the pod, the Service and the volume claims after the Sandbox.
func (client *Client) DeleteSandbox(ctx context.Context, name string) error {
	err := client.sandboxes().Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// ListSandboxes returns the Sandboxes that match the label selector.
func (client *Client) ListSandboxes(ctx context.Context, selector string) ([]*Sandbox, error) {
	list, err := client.sandboxes().List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	sandboxes := make([]*Sandbox, 0, len(list.Items))
	for index := range list.Items {
		sandbox, err := sandboxFromUnstructured(&list.Items[index])
		if err != nil {
			return nil, err
		}
		sandboxes = append(sandboxes, sandbox)
	}
	return sandboxes, nil
}

// CheckReady fails when the adapter cannot do its work: it cannot list
// Sandboxes (the CRD is not installed, or the role is wrong), or a policy that
// every sandbox relies on is missing.
func (client *Client) CheckReady(ctx context.Context) error {
	if _, err := client.sandboxes().List(ctx, metav1.ListOptions{Limit: 1}); err != nil {
		return fmt.Errorf("list sandboxes: %w", err)
	}
	for _, policy := range []string{DefaultDenyEgressPolicy, IngressFromRunnerPolicy} {
		if _, err := client.networkPolicies().Get(ctx, policy, metav1.GetOptions{}); err != nil {
			return fmt.Errorf("network policy %s: %w", policy, err)
		}
	}
	return nil
}

// Wait looks at the Sandbox until done returns true or an error, or ctx ends.
// It returns ErrNotFound if the Sandbox is deleted meanwhile.
func (client *Client) Wait(ctx context.Context, name string, done func(*Sandbox) (bool, error)) (*Sandbox, error) {
	for {
		sandbox, err := client.GetSandbox(ctx, name)
		if err != nil {
			return nil, err
		}
		if finished, err := done(sandbox); finished || err != nil {
			return sandbox, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(client.pollInterval):
		}
	}
}

// WaitGone returns when the Sandbox does not exist. The pod, the Service and
// the claims go a little later.
func (client *Client) WaitGone(ctx context.Context, name string) error {
	_, err := client.Wait(ctx, name, func(*Sandbox) (bool, error) { return false, nil })
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
