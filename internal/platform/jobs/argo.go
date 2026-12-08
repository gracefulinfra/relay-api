package jobs

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Labels on every workflow Relay submits.
const (
	LabelJobID   = "relay.job-id"
	LabelAttempt = "relay.job-attempt"
	LabelKind    = "relay.job-kind"
)

// InventoryOutput is the workflow's global output parameter holding the JSON array of Artifacts, which the
// reconciler reads when a callback never arrived.
const InventoryOutput = "inventory"

// ResultOutput is the global output parameter holding the JSON object a callback sends as "result".
const ResultOutput = "result"

// Workflow is a submission from a named WorkflowTemplate. Nothing else can be expressed, on purpose: the
// cluster refuses inline workflows (templateReferencing: Strict).
type Workflow struct {
	Name       string
	Template   string
	Labels     map[string]string
	Parameters map[string]string
}

// WorkflowStatus is what Relay reads back.
type WorkflowStatus struct {
	Labels  map[string]string
	Phase   string // "", Pending, Running, Succeeded, Failed, Error
	Message string
	Outputs map[string]string
}

// Errors an Argo client returns.
var (
	ErrWorkflowExists   = errors.New("workflow already exists")
	ErrWorkflowNotFound = errors.New("workflow not found")
	// ErrWorkflowRejected means the cluster refused the manifest; sending it again will not help.
	ErrWorkflowRejected = errors.New("workflow rejected")
)

// Argo creates and reads workflows in the media namespace.
type Argo interface {
	Submit(ctx context.Context, w Workflow) error
	Get(ctx context.Context, name string) (WorkflowStatus, error)
}

// WorkflowName is deterministic, so resubmitting an attempt conflicts instead of running twice.
func WorkflowName(jobID uuid.UUID, attempt int32) string {
	return "relay-" + strings.ReplaceAll(jobID.String(), "-", "") + "-" + strconv.Itoa(int(attempt))
}

// KubeArgo talks to the Kubernetes API for workflows.argoproj.io. It needs only create and get.
type KubeArgo struct {
	BaseURL   string // for example https://kubernetes.default.svc
	Namespace string
	// TokenFile is re-read on every request because projected ServiceAccount tokens rotate.
	TokenFile string
	HTTP      *http.Client
}

// NewKubeArgo builds a client that trusts caFile for an https URL (the system roots when caFile is empty).
func NewKubeArgo(baseURL, namespace, tokenFile, caFile string) (*KubeArgo, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" && strings.HasPrefix(baseURL, "https://") {
		pem, err := os.ReadFile(caFile) //nolint:gosec // operator configuration
		if err != nil {
			return nil, fmt.Errorf("argo: read CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("argo: CA file holds no certificate")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &KubeArgo{BaseURL: strings.TrimRight(baseURL, "/"), Namespace: namespace, TokenFile: tokenFile,
		HTTP: &http.Client{Transport: transport, Timeout: 30 * time.Second}}, nil
}

type kubeParameter struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type kubeWorkflow struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels,omitempty"`
	} `json:"metadata"`
	Spec struct {
		WorkflowTemplateRef struct {
			Name string `json:"name"`
		} `json:"workflowTemplateRef"`
		Arguments struct {
			Parameters []kubeParameter `json:"parameters,omitempty"`
		} `json:"arguments"`
	} `json:"spec"`
}

func (k *KubeArgo) collection() string {
	return k.BaseURL + "/apis/argoproj.io/v1alpha1/namespaces/" + url.PathEscape(k.Namespace) + "/workflows"
}

// Submit implements Argo.
func (k *KubeArgo) Submit(ctx context.Context, w Workflow) error {
	m := kubeWorkflow{APIVersion: "argoproj.io/v1alpha1", Kind: "Workflow"}
	m.Metadata.Name, m.Metadata.Namespace, m.Metadata.Labels = w.Name, k.Namespace, w.Labels
	m.Spec.WorkflowTemplateRef.Name = w.Template
	names := make([]string, 0, len(w.Parameters))
	for n := range w.Parameters {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		m.Spec.Arguments.Parameters = append(m.Spec.Arguments.Parameters, kubeParameter{Name: n, Value: w.Parameters[n]})
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	status, resp, err := k.do(ctx, http.MethodPost, k.collection(), body)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusCreated, http.StatusAccepted:
		return nil
	case http.StatusConflict:
		return ErrWorkflowExists
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s", ErrWorkflowRejected, kubeMessage(resp))
	default:
		return fmt.Errorf("argo: create workflow: HTTP %d: %s", status, kubeMessage(resp))
	}
}

// Get implements Argo.
func (k *KubeArgo) Get(ctx context.Context, name string) (WorkflowStatus, error) {
	status, resp, err := k.do(ctx, http.MethodGet, k.collection()+"/"+url.PathEscape(name), nil)
	if err != nil {
		return WorkflowStatus{}, err
	}
	if status == http.StatusNotFound {
		return WorkflowStatus{}, ErrWorkflowNotFound
	}
	if status != http.StatusOK {
		return WorkflowStatus{}, fmt.Errorf("argo: get workflow: HTTP %d: %s", status, kubeMessage(resp))
	}
	var w struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Status struct {
			Phase   string `json:"phase"`
			Message string `json:"message"`
			Outputs struct {
				Parameters []kubeParameter `json:"parameters"`
			} `json:"outputs"`
		} `json:"status"`
	}
	if err := json.Unmarshal(resp, &w); err != nil {
		return WorkflowStatus{}, fmt.Errorf("argo: decode workflow: %w", err)
	}
	out := WorkflowStatus{Labels: w.Metadata.Labels, Phase: w.Status.Phase, Message: w.Status.Message, Outputs: map[string]string{}}
	for _, p := range w.Status.Outputs.Parameters {
		out.Outputs[p.Name] = p.Value
	}
	return out, nil
}

func (k *KubeArgo) do(ctx context.Context, method, target string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if k.TokenFile != "" {
		token, err := os.ReadFile(k.TokenFile)
		if err != nil {
			return 0, nil, fmt.Errorf("argo: read token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("argo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("argo: read response: %w", err)
	}
	return resp.StatusCode, data, nil
}

// kubeMessage is the "message" of a Kubernetes Status response.
func kubeMessage(body []byte) string {
	var s struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &s) == nil && s.Message != "" {
		return truncate(s.Message, 500)
	}
	return truncate(string(body), 500)
}
