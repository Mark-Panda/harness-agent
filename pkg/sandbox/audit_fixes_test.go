package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/google/uuid"
)

func TestClient503WithOutcomeKnownDoesNotTriggerToolOutcomeUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(HeaderOutcome, "known")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error_code":"sandbox_unavailable"}`))
	}))
	defer srv.Close()

	client, err := NewClient(Config{Endpoint: srv.URL, Token: "tok", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Execute(context.Background(), Request{Tool: "shell_exec", Arguments: json.RawMessage(`{}`)})
	if !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
	}
	if errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("503 with X-Harness-Outcome: known must NOT wrap ErrToolOutcomeUnknown: %v", err)
	}
}

func TestClientAllowsRequestTimeoutPlusAcquireGraceBeyondDefaultTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(180 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"ok":true}}`))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Endpoint: srv.URL, Token: "tok", AllowInsecure: true,
		Timeout: 80 * time.Millisecond, AcquireGrace: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Execute(context.Background(), Request{
		Tool: "shell_exec", Arguments: json.RawMessage(`{}`), TimeoutMS: 120,
	})
	if err != nil || !strings.Contains(string(resp.Output), `"ok":true`) {
		t.Fatalf("Execute() = %+v, %v", resp, err)
	}
}

func TestBlockedSandboxAddressIncludesAWSIPv6IMDS(t *testing.T) {
	if !blockedSandboxAddress(net.ParseIP("fd00:ec2::254")) {
		t.Fatal("expected AWS IPv6 IMDS fd00:ec2::254 to be blocked")
	}
}

func TestOpenSandboxHTTPTimeoutReturnsToolOutcomeUnknown(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, _ opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			return &opensandbox.Execution{
				Stdout: []opensandbox.OutputMessage{{Text: `{"timeout":true,"error":"timed out"}`}},
			}, nil
		}
	}
	runner := newOpenSandboxRunnerWithBackend(OpenSandboxConfig{
		Endpoint: "https://sandbox.example", WorkspaceDir: "/workspace", TTL: 15 * time.Minute,
		Timeout: 30 * time.Second, MaxResponseBytes: 1024 * 1024, MaxOutputBytes: 64 * 1024,
		MaxReadBytes: 256 * 1024, MaxWriteBytes: 256 * 1024, MaxResults: 200,
	}, backend)
	uid, sid := uuid.New(), uuid.New()
	_, err := runner.Execute(context.Background(), Request{
		Tool: "http_request", UserID: &uid, SessionID: &sid,
		Arguments: json.RawMessage(`{"method":"POST","url":"https://example.com/pay"}`),
	})
	if !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("urllib timeout err = %v, want ErrToolOutcomeUnknown", err)
	}
}
