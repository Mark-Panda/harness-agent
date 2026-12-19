package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
)

// openSandboxBackend 封装 OpenSandbox 生命周期控制面，便于单元测试替换。
type openSandboxBackend interface {
	Create(ctx context.Context, opts opensandbox.SandboxCreateOptions) (openSandboxInstance, error)
	Connect(ctx context.Context, sandboxID string) (openSandboxInstance, error)
	Kill(ctx context.Context, sandboxID string) error
	// List 按元数据（AND 语义）列出全部未终止的沙箱 ID，用于会话/账号级回收与跨副本孤儿清理。
	List(ctx context.Context, metadata map[string]string) ([]string, error)
	// Alive 判断沙箱是否仍存活；404/410 或已终止返回 false。
	Alive(ctx context.Context, sandboxID string) (bool, error)
}

// openSandboxInstance 封装单个 OpenSandbox 实例的数据面操作。
type openSandboxInstance interface {
	ID() string
	RunCommand(ctx context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error)
	DownloadFile(ctx context.Context, remotePath string) (io.ReadCloser, error)
	UploadFiles(ctx context.Context, entries []opensandbox.UploadFileEntry) error
	GetFileInfo(ctx context.Context, remotePath string) (map[string]opensandbox.FileInfo, error)
	ListDirectory(ctx context.Context, remotePath string) ([]opensandbox.FileInfo, error)
	SearchFiles(ctx context.Context, dir, pattern string) ([]opensandbox.FileInfo, error)
	CreateDirectory(ctx context.Context, remotePath string, mode int) error
	DeleteDirectory(ctx context.Context, remotePath string) error
	Renew(ctx context.Context, ttl time.Duration) error
	Kill(ctx context.Context) error
	Close() error
}

type sdkOpenSandboxBackend struct {
	connCfg      opensandbox.ConnectionConfig
	readyTimeout time.Duration
	lifecycle    *opensandbox.LifecycleClient
}

func newSDKOpenSandboxBackend(connCfg opensandbox.ConnectionConfig, readyTimeout time.Duration) *sdkOpenSandboxBackend {
	options := []opensandbox.Option{}
	if connCfg.HTTPClient != nil {
		options = append(options, opensandbox.WithHTTPClient(connCfg.HTTPClient))
	}
	return &sdkOpenSandboxBackend{
		connCfg: connCfg, readyTimeout: readyTimeout,
		lifecycle: opensandbox.NewLifecycleClient(connCfg.GetBaseURL()+"/"+opensandbox.APIVersion, connCfg.GetAPIKey(), options...),
	}
}

func (b *sdkOpenSandboxBackend) Create(ctx context.Context, opts opensandbox.SandboxCreateOptions) (openSandboxInstance, error) {
	sb, err := opensandbox.CreateSandbox(ctx, b.connCfg, opts)
	if err != nil {
		return nil, err
	}
	return &sdkOpenSandboxInstance{sb: sb}, nil
}

func (b *sdkOpenSandboxBackend) Connect(ctx context.Context, sandboxID string) (openSandboxInstance, error) {
	sb, err := opensandbox.ConnectSandbox(ctx, b.connCfg, sandboxID, opensandbox.ReadyOptions{
		Timeout: b.readyTimeout,
	})
	if err != nil {
		return nil, err
	}
	return &sdkOpenSandboxInstance{sb: sb}, nil
}

func (b *sdkOpenSandboxBackend) Kill(ctx context.Context, sandboxID string) error {
	return b.lifecycle.DeleteSandbox(ctx, sandboxID)
}

// openSandboxListPageSize 是按元数据批量回收时的分页大小。
const openSandboxListPageSize = 100

// openSandboxMaxListPages 限制单次回收扫描的页数，防止异常分页导致死循环。
const openSandboxMaxListPages = 50

func (b *sdkOpenSandboxBackend) List(ctx context.Context, metadata map[string]string) ([]string, error) {
	ids := make([]string, 0)
	for page := 1; page <= openSandboxMaxListPages; page++ {
		resp, err := b.lifecycle.ListSandboxes(ctx, opensandbox.ListOptions{
			States: []opensandbox.SandboxState{
				opensandbox.StatePending, opensandbox.StateRunning, opensandbox.StatePausing, opensandbox.StatePaused,
			},
			Metadata: metadata, Page: page, PageSize: openSandboxListPageSize,
		})
		if err != nil {
			return ids, err
		}
		for _, item := range resp.Items {
			if item.ID != "" {
				ids = append(ids, item.ID)
			}
		}
		if !resp.Pagination.HasNextPage || len(resp.Items) == 0 {
			break
		}
	}
	return ids, nil
}

func (b *sdkOpenSandboxBackend) Alive(ctx context.Context, sandboxID string) (bool, error) {
	info, err := b.lifecycle.GetSandbox(ctx, sandboxID)
	if err != nil {
		if isOpenSandboxNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if info == nil {
		return false, errors.New("opensandbox: empty sandbox info")
	}
	switch info.Status.State {
	case opensandbox.StateTerminated, opensandbox.StateFailed, opensandbox.StateStopping:
		return false, nil
	default:
		return true, nil
	}
}

type sdkOpenSandboxInstance struct {
	sb *opensandbox.Sandbox
}

func (i *sdkOpenSandboxInstance) ID() string { return i.sb.ID() }

func (i *sdkOpenSandboxInstance) RunCommand(ctx context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
	return i.sb.RunCommandWithOpts(ctx, req, nil)
}

func (i *sdkOpenSandboxInstance) DownloadFile(ctx context.Context, remotePath string) (io.ReadCloser, error) {
	return i.sb.DownloadFile(ctx, remotePath, "")
}

func (i *sdkOpenSandboxInstance) UploadFiles(ctx context.Context, entries []opensandbox.UploadFileEntry) error {
	return i.sb.UploadFiles(ctx, entries)
}

func (i *sdkOpenSandboxInstance) GetFileInfo(ctx context.Context, remotePath string) (map[string]opensandbox.FileInfo, error) {
	return i.sb.GetFileInfo(ctx, remotePath)
}

func (i *sdkOpenSandboxInstance) ListDirectory(ctx context.Context, remotePath string) ([]opensandbox.FileInfo, error) {
	return i.sb.ListDirectoryWithDepth(ctx, remotePath, 1)
}

func (i *sdkOpenSandboxInstance) SearchFiles(ctx context.Context, dir, pattern string) ([]opensandbox.FileInfo, error) {
	return i.sb.SearchFiles(ctx, dir, pattern)
}

func (i *sdkOpenSandboxInstance) CreateDirectory(ctx context.Context, remotePath string, mode int) error {
	return i.sb.CreateDirectory(ctx, remotePath, mode)
}

func (i *sdkOpenSandboxInstance) DeleteDirectory(ctx context.Context, remotePath string) error {
	return i.sb.DeleteDirectory(ctx, remotePath)
}

func (i *sdkOpenSandboxInstance) Renew(ctx context.Context, ttl time.Duration) error {
	_, err := i.sb.Renew(ctx, ttl)
	return err
}

func (i *sdkOpenSandboxInstance) Kill(ctx context.Context) error {
	return i.sb.Kill(ctx)
}

func (i *sdkOpenSandboxInstance) Close() error {
	return i.sb.Close()
}

// newSafeSandboxHTTPClient 构造禁止代理、禁止重定向并阻断云元数据地址的 HTTP 客户端。
func newSafeSandboxHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = safeDialContext
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
