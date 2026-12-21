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
	connCfg        opensandbox.ConnectionConfig
	readyTimeout   time.Duration
	maxStdoutBytes int
	maxStderrBytes int
	lifecycle      *opensandbox.LifecycleClient
}

const (
	defaultSDKMaxStdoutBytes = 1280 * 1024
	defaultSDKMaxStderrBytes = 256 * 1024
)

func newSDKOpenSandboxBackend(connCfg opensandbox.ConnectionConfig, readyTimeout time.Duration, maxStdoutBytes ...int) *sdkOpenSandboxBackend {
	options := []opensandbox.Option{}
	if connCfg.HTTPClient != nil {
		options = append(options, opensandbox.WithHTTPClient(connCfg.HTTPClient))
	}
	limit := defaultSDKMaxStdoutBytes
	if len(maxStdoutBytes) > 0 && maxStdoutBytes[0] > limit {
		limit = maxStdoutBytes[0]
	}
	return &sdkOpenSandboxBackend{
		connCfg: connCfg, readyTimeout: readyTimeout,
		maxStdoutBytes: limit, maxStderrBytes: defaultSDKMaxStderrBytes,
		lifecycle: opensandbox.NewLifecycleClient(connCfg.GetBaseURL()+"/"+opensandbox.APIVersion, connCfg.GetAPIKey(), options...),
	}
}

func (b *sdkOpenSandboxBackend) Create(ctx context.Context, opts opensandbox.SandboxCreateOptions) (openSandboxInstance, error) {
	sb, err := opensandbox.CreateSandbox(ctx, b.connCfg, opts)
	if err != nil {
		return nil, err
	}
	return &sdkOpenSandboxInstance{sb: sb, maxStdoutBytes: b.maxStdoutBytes, maxStderrBytes: b.maxStderrBytes}, nil
}

func (b *sdkOpenSandboxBackend) Connect(ctx context.Context, sandboxID string) (openSandboxInstance, error) {
	sb, err := opensandbox.ConnectSandbox(ctx, b.connCfg, sandboxID, opensandbox.ReadyOptions{
		Timeout: b.readyTimeout,
	})
	if err != nil {
		return nil, err
	}
	return &sdkOpenSandboxInstance{sb: sb, maxStdoutBytes: b.maxStdoutBytes, maxStderrBytes: b.maxStderrBytes}, nil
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
	sb             *opensandbox.Sandbox
	maxStdoutBytes int
	maxStderrBytes int
}

func (i *sdkOpenSandboxInstance) ID() string { return i.sb.ID() }

// RunCommand 使用 SkipAccumulation + 有界流式回调收集输出，防止容器内恶意海量 stdout/stderr 打爆宿主机内存。
func (i *sdkOpenSandboxInstance) RunCommand(ctx context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
	stdoutLimit := i.maxStdoutBytes
	if stdoutLimit <= 0 {
		stdoutLimit = defaultSDKMaxStdoutBytes
	}
	stderrLimit := i.maxStderrBytes
	if stderrLimit <= 0 {
		stderrLimit = defaultSDKMaxStderrBytes
	}
	var (
		stdout      []opensandbox.OutputMessage
		stderr      []opensandbox.OutputMessage
		stdoutBytes int
		stderrBytes int
	)
	appendBounded := func(dst *[]opensandbox.OutputMessage, used *int, limit int, msg opensandbox.OutputMessage) {
		if *used >= limit || len(msg.Text) == 0 {
			return
		}
		remaining := limit - *used
		if len(msg.Text) > remaining {
			truncated := truncateUTF8(msg.Text, remaining)
			// 剩余 1~3 字节不足以容纳下一个多字节 UTF-8 字符时直接封顶，
			// 避免追加空帧导致切片无界增长或后续单字节 ASCII 乱序挤入。
			if len(truncated) == 0 {
				*used = limit
				return
			}
			msg.Text = truncated
			*used = limit
			*dst = append(*dst, msg)
			return
		}
		*used += len(msg.Text)
		*dst = append(*dst, msg)
	}
	handlers := &opensandbox.ExecutionHandlers{
		SkipAccumulation: true,
		OnStdout: func(msg opensandbox.OutputMessage) error {
			appendBounded(&stdout, &stdoutBytes, stdoutLimit, msg)
			return nil
		},
		OnStderr: func(msg opensandbox.OutputMessage) error {
			appendBounded(&stderr, &stderrBytes, stderrLimit, msg)
			return nil
		},
	}
	exec, err := i.sb.RunCommandWithOpts(ctx, req, handlers)
	if exec != nil {
		exec.Stdout = stdout
		exec.Stderr = stderr
	}
	return exec, err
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
