package xGrpc_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bamboo-services/bamboo-base-go/application/v2"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/control"
	xGrpc "github.com/bamboo-services/bamboo-base-go/plugins/grpc/v2"
	xGrpcConst "github.com/bamboo-services/bamboo-base-go/plugins/grpc/v2/constant"
	"github.com/bamboo-services/bamboo-base-go/plugins/grpc/v2/grpcresult"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// trackingListener 包装底层 net.Listener，用于精确观测 Close 调用次数。
type trackingListener struct {
	net.Listener
	closeCount atomic.Int32
}

func (l *trackingListener) Close() error {
	l.closeCount.Add(1)
	return l.Listener.Close()
}

// newTempUnixSocketPath 优先在 t.TempDir() 中分配 UDS socket 路径；
// 当宿主环境（如 macOS /var/folders/...）导致路径超过 sun_path 104 字节上限时，
// 自动回退至短临时目录并在测试结束时自动清理。
func newTempUnixSocketPath(t *testing.T, name string) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), name)
	if len(sockPath) < 100 {
		return sockPath
	}
	dir, err := os.MkdirTemp("/tmp", "xg-*")
	if err != nil {
		t.Fatalf("创建短临时目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

func buildUnixTestClient(t *testing.T, sockPath string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("连接 UDS gRPC 服务失败: %v", err)
	}
	return cc
}

// TestPlugin_WithListenerUDS 验证 WithListener 托管 Unix Domain Socket 的完整生命周期：
// 启动前/后 Addr 与 Listener 状态、真实 Unary/Stream RPC 调用、重复启动保护以及优雅停机释放 socket。
func TestPlugin_WithListenerUDS(t *testing.T) {
	sockPath := newTempUnixSocketPath(t, "s.sock")
	rawLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("创建 UDS 监听器失败: %v", err)
	}
	ln := &trackingListener{Listener: rawLn}

	_, factory := xGrpc.New(
		xGrpc.WithListener(ln),
		xGrpc.WithService(func(_ context.Context, s *grpc.Server) {
			s.RegisterService(&testServiceDesc, struct{}{})
		}),
	)

	plugin := factory().(*xGrpc.Plugin)

	// Start 前：Addr 返回预注入监听地址，Listener 尚未接管返回 nil
	if got := plugin.Addr(); got != sockPath {
		t.Fatalf("Start 前 Addr() 期望 %q, 得到 %q", sockPath, got)
	}
	if got := plugin.Listener(); got != nil {
		t.Fatalf("Start 前 Listener() 期望 nil, 得到 %v", got)
	}

	startCtx, cancelStart := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStart()
	if startErr := plugin.Start(startCtx); startErr != nil {
		t.Fatalf("Start 失败: %v", startErr)
	}

	if got := plugin.Addr(); got != sockPath {
		t.Fatalf("Start 后 Addr() 期望 %q, 得到 %q", sockPath, got)
	}
	if got := plugin.Listener(); got != ln {
		t.Fatalf("Start 后 Listener() 未返回注入实例: got=%v, want=%v", got, ln)
	}
	if got := plugin.Listener().Addr().Network(); got != "unix" {
		t.Fatalf("Listener 网络类型期望 unix, 得到 %q", got)
	}

	// 重复启动必须返回 InvalidState 且不影响已运行的监听器
	dupErr := plugin.Start(context.Background())
	if dupErr == nil {
		t.Fatal("重复调用 Start 必须失败")
	}
	if dupErr.Code.Code != grpcresult.InvalidState.Code {
		t.Fatalf("重复启动错误码期望 %d, 得到 %d", grpcresult.InvalidState.Code, dupErr.Code.Code)
	}
	if !errors.Is(dupErr, xGrpc.ErrServerAlreadyStarted) {
		t.Fatalf("重复启动必须保留 ErrServerAlreadyStarted 根因, 得到: %v", dupErr)
	}
	if ln.closeCount.Load() != 0 {
		t.Fatalf("重复启动失败不得关闭运行中的监听器, closeCount=%d", ln.closeCount.Load())
	}

	runDone := make(chan *apperr.Error, 1)
	go func() {
		runDone <- plugin.Run(context.Background())
	}()

	time.Sleep(50 * time.Millisecond)

	cc := buildUnixTestClient(t, sockPath)
	defer func() { _ = cc.Close() }()

	// 1. 真实 Unary RPC 调用与追踪 Trailer 校验
	var trailerMD metadata.MD
	var out wrapperspb.StringValue
	reqMD := metadata.Pairs(xGrpcConst.MetadataRequestUUID.String(), "uds-trace-001")
	callCtx := metadata.NewOutgoingContext(context.Background(), reqMD)
	if invokeErr := cc.Invoke(callCtx, "/test.TestService/UnarySuccess", wrapperspb.String("hello"), &out, grpc.Trailer(&trailerMD)); invokeErr != nil {
		t.Fatalf("UDS UnarySuccess 调用失败: %v", invokeErr)
	}
	if out.GetValue() != "ok:uds-trace-001" {
		t.Fatalf("UDS UnarySuccess 返回值不符合预期: %q", out.GetValue())
	}
	if vals := trailerMD.Get(xGrpcConst.TrailerRequestUUID.String()); len(vals) == 0 || vals[0] != "uds-trace-001" {
		t.Fatalf("UDS Unary TrailerRequestUUID 未写回: %v", vals)
	}

	// 2. 真实 Stream RPC 调用校验
	var streamTrailer metadata.MD
	stream, err := cc.NewStream(context.Background(), &testServiceDesc.Streams[0], "/test.TestService/StreamPingPong", grpc.Trailer(&streamTrailer))
	if err != nil {
		t.Fatalf("UDS NewStream 失败: %v", err)
	}
	_ = stream.CloseSend()
	for {
		var dummy wrapperspb.StringValue
		recvErr := stream.RecvMsg(&dummy)
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			t.Fatalf("UDS RecvMsg 失败: %v", recvErr)
		}
	}
	if vals := streamTrailer.Get(xGrpcConst.TrailerRequestUUID.String()); len(vals) == 0 || vals[0] == "" {
		t.Fatalf("UDS Stream TrailerRequestUUID 未写回: %v", vals)
	}

	// 优雅关机
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStop()
	if stopErr := plugin.Stop(stopCtx); stopErr != nil {
		t.Fatalf("Stop 失败: %v", stopErr)
	}

	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("Run 退出返回错误: %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run 未在 Stop 后退出")
	}

	if ln.closeCount.Load() == 0 {
		t.Fatal("Stop 后外部托管监听器未被关闭")
	}
	if _, statErr := os.Stat(sockPath); !os.IsNotExist(statErr) {
		t.Fatalf("Stop 后 UDS socket 文件应被释放清理, statErr=%v", statErr)
	}

	// 停机后再次 Start 仍应返回 ErrServerAlreadyStarted
	afterStopErr := plugin.Start(context.Background())
	if afterStopErr == nil || !errors.Is(afterStopErr, xGrpc.ErrServerAlreadyStarted) {
		t.Fatalf("停机后再次 Start 应返回 ErrServerAlreadyStarted, 得到: %v", afterStopErr)
	}
}

// TestPlugin_ListenerFactoryUDS 验证 WithListenerFactory 在构造期零网络 I/O，
// 仅在 Start 阶段按需惰性创建 UDS 监听器，并正常完成真实 gRPC 调用与优雅 Stop。
func TestPlugin_ListenerFactoryUDS(t *testing.T) {
	sockPath := newTempUnixSocketPath(t, "s.sock")
	var createCount atomic.Int32

	_, factory := xGrpc.New(
		xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
			createCount.Add(1)
			var lc net.ListenConfig
			return lc.Listen(ctx, "unix", sockPath)
		}),
		xGrpc.WithService(func(_ context.Context, s *grpc.Server) {
			s.RegisterService(&testServiceDesc, struct{}{})
		}),
	)

	// New 阶段绝不能触发监听器工厂
	if createCount.Load() != 0 {
		t.Fatalf("New 构造期不得调用 ListenerFactory, 实际调用次数: %d", createCount.Load())
	}

	plugin := factory().(*xGrpc.Plugin)

	// factory() 构造实例阶段绝不能触发监听器工厂，socket 文件尚未创建
	if createCount.Load() != 0 {
		t.Fatalf("factory() 实例构造期不得调用 ListenerFactory, 实际调用次数: %d", createCount.Load())
	}
	if _, statErr := os.Stat(sockPath); !os.IsNotExist(statErr) {
		t.Fatalf("Start 前不应存在 UDS socket 文件, statErr=%v", statErr)
	}
	if got := plugin.Addr(); got != "" {
		t.Fatalf("Start 前 WithListenerFactory 的 Addr() 期望空字符串, 得到 %q", got)
	}
	if got := plugin.Listener(); got != nil {
		t.Fatalf("Start 前 Listener() 期望 nil, 得到 %v", got)
	}

	startCtx, cancelStart := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStart()
	if startErr := plugin.Start(startCtx); startErr != nil {
		t.Fatalf("Start 失败: %v", startErr)
	}

	if createCount.Load() != 1 {
		t.Fatalf("Start 应仅调用一次 ListenerFactory, 实际调用次数: %d", createCount.Load())
	}
	if got := plugin.Addr(); got != sockPath {
		t.Fatalf("Start 后 Addr() 期望 %q, 得到 %q", sockPath, got)
	}
	if plugin.Listener() == nil || plugin.Listener().Addr().String() != sockPath {
		t.Fatalf("Start 后 Listener() 地址异常: %v", plugin.Listener())
	}

	runDone := make(chan *apperr.Error, 1)
	go func() {
		runDone <- plugin.Run(context.Background())
	}()

	time.Sleep(50 * time.Millisecond)

	cc := buildUnixTestClient(t, sockPath)
	defer func() { _ = cc.Close() }()

	var out wrapperspb.StringValue
	reqMD := metadata.Pairs(xGrpcConst.MetadataRequestUUID.String(), "lazy-uds-001")
	callCtx := metadata.NewOutgoingContext(context.Background(), reqMD)
	if invokeErr := cc.Invoke(callCtx, "/test.TestService/UnarySuccess", wrapperspb.String("ping"), &out); invokeErr != nil {
		t.Fatalf("惰性 UDS UnarySuccess 调用失败: %v", invokeErr)
	}
	if out.GetValue() != "ok:lazy-uds-001" {
		t.Fatalf("惰性 UDS 返回值不符合预期: %q", out.GetValue())
	}

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStop()
	if stopErr := plugin.Stop(stopCtx); stopErr != nil {
		t.Fatalf("Stop 失败: %v", stopErr)
	}

	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("Run 退出返回错误: %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run 未在 Stop 后退出")
	}

	if _, statErr := os.Stat(sockPath); !os.IsNotExist(statErr) {
		t.Fatalf("Stop 后 UDS socket 文件应被释放清理, statErr=%v", statErr)
	}
}

// TestPlugin_ListenerFactoryErrors 验证 ListenerFactory 各类失败返回均按
// normalizeLifecycleErr 契约正确归因，且不会泄漏半成品监听器。
func TestPlugin_ListenerFactoryErrors(t *testing.T) {
	t.Run("普通错误归入内部错误并保留根因", func(t *testing.T) {
		rootErr := errors.New("socket path permission denied")
		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				return nil, rootErr
			}),
		)
		p := factory().(*xGrpc.Plugin)

		startErr := p.Start(context.Background())
		if startErr == nil {
			t.Fatal("期望 Start 返回错误")
		}
		if startErr.Code.Code != grpcresult.InternalError.Code {
			t.Fatalf("错误码期望 %d, 得到 %d", grpcresult.InternalError.Code, startErr.Code.Code)
		}
		if !errors.Is(startErr, rootErr) {
			t.Fatalf("底层根因丢失: %v", startErr)
		}
		if p.Listener() != nil {
			t.Fatalf("Start 失败后 Listener() 必须为 nil, 得到: %v", p.Listener())
		}
	})

	t.Run("结构化错误沿用既有错误码", func(t *testing.T) {
		rootErr := apperr.New(grpcresult.ParameterError, "非法监听路径")
		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				return nil, rootErr
			}),
		)
		p := factory().(*xGrpc.Plugin)

		startErr := p.Start(context.Background())
		if startErr == nil {
			t.Fatal("期望 Start 返回错误")
		}
		if startErr.Code.Code != grpcresult.ParameterError.Code {
			t.Fatalf("错误码期望 %d, 得到 %d", grpcresult.ParameterError.Code, startErr.Code.Code)
		}
		if !errors.Is(startErr, rootErr) {
			t.Fatalf("结构化错误根因丢失: %v", startErr)
		}
	})

	t.Run("超时错误归一为控制类错误码", func(t *testing.T) {
		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				return nil, context.DeadlineExceeded
			}),
		)
		p := factory().(*xGrpc.Plugin)

		startErr := p.Start(context.Background())
		if startErr == nil {
			t.Fatal("期望 Start 返回错误")
		}
		if startErr.Code.Code != control.DeadlineExceeded.Code {
			t.Fatalf("错误码期望 %d, 得到 %d", control.DeadlineExceeded.Code, startErr.Code.Code)
		}
		if !errors.Is(startErr, context.DeadlineExceeded) {
			t.Fatalf("原生 DeadlineExceeded 根因丢失: %v", startErr)
		}
	})

	t.Run("返回空监听器与空错误时归因 ErrNilListener", func(t *testing.T) {
		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				return nil, nil
			}),
		)
		p := factory().(*xGrpc.Plugin)

		startErr := p.Start(context.Background())
		if startErr == nil {
			t.Fatal("工厂返回 (nil, nil) 时 Start 必须报错")
		}
		if startErr.Code.Code != grpcresult.InternalError.Code {
			t.Fatalf("错误码期望 %d, 得到 %d", grpcresult.InternalError.Code, startErr.Code.Code)
		}
		if !errors.Is(startErr, xGrpc.ErrNilListener) {
			t.Fatalf("期望保留 ErrNilListener 根因, 得到: %v", startErr)
		}
	})

	t.Run("同时返回监听器与错误时立即关闭防泄漏", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("准备测试监听器失败: %v", err)
		}
		tracked := &trackingListener{Listener: rawLn}
		rootErr := errors.New("partial setup failure")

		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				return tracked, rootErr
			}),
		)
		p := factory().(*xGrpc.Plugin)

		startErr := p.Start(context.Background())
		if startErr == nil || !errors.Is(startErr, rootErr) {
			t.Fatalf("期望返回 rootErr, 得到: %v", startErr)
		}
		if tracked.closeCount.Load() != 1 {
			t.Fatalf("期望立即关闭泄漏的监听器 1 次, 实际关闭次数: %d", tracked.closeCount.Load())
		}
	})
}

// TestPlugin_ListenerPriorityAndNilOptions 验证选项优先级
// WithListenerFactory > WithListener > WithAddr，以及 nil 选项被安全忽略。
func TestPlugin_ListenerPriorityAndNilOptions(t *testing.T) {
	t.Run("WithListenerFactory 优先于 WithListener 与 WithAddr", func(t *testing.T) {
		unusedLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("创建备用监听器失败: %v", err)
		}
		unusedTracked := &trackingListener{Listener: unusedLn}
		defer func() { _ = unusedTracked.Close() }()

		sockPath := newTempUnixSocketPath(t, "p.sock")
		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				var lc net.ListenConfig
				return lc.Listen(ctx, "unix", sockPath)
			}),
			xGrpc.WithListener(unusedTracked),
			xGrpc.WithAddr("127.0.0.1:0"),
		)
		p := factory().(*xGrpc.Plugin)

		if startErr := p.Start(context.Background()); startErr != nil {
			t.Fatalf("Start 失败: %v", startErr)
		}
		defer func() { _ = p.Stop(context.Background()) }()

		if p.Addr() != sockPath {
			t.Fatalf("期望优先采用 WithListenerFactory 地址 %q, 实际得到 %q", sockPath, p.Addr())
		}
		if unusedTracked.closeCount.Load() != 0 {
			t.Fatalf("未被选中的 WithListener 不得被关闭, closeCount=%d", unusedTracked.closeCount.Load())
		}
	})

	t.Run("WithListener 优先于 WithAddr 且 nil 选项不覆盖配置", func(t *testing.T) {
		sockPath := newTempUnixSocketPath(t, "l.sock")
		rawLn, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("创建 UDS 监听器失败: %v", err)
		}

		_, factory := xGrpc.New(
			xGrpc.WithListener(rawLn),
			xGrpc.WithListener(nil),
			xGrpc.WithListenerFactory(nil),
			xGrpc.WithAddr("127.0.0.1:0"),
		)
		p := factory().(*xGrpc.Plugin)

		if startErr := p.Start(context.Background()); startErr != nil {
			t.Fatalf("Start 失败: %v", startErr)
		}
		defer func() { _ = p.Stop(context.Background()) }()

		if p.Listener() != rawLn || p.Addr() != sockPath {
			t.Fatalf("期望使用 WithListener 注入的 UDS 监听器, got=%q", p.Addr())
		}
	})

	t.Run("仅传入 nil 监听选项时回退到 WithAddr", func(t *testing.T) {
		_, factory := xGrpc.New(
			xGrpc.WithListener(nil),
			xGrpc.WithListenerFactory(nil),
			xGrpc.WithAddr("127.0.0.1:0"),
		)
		p := factory().(*xGrpc.Plugin)

		if startErr := p.Start(context.Background()); startErr != nil {
			t.Fatalf("Start 失败: %v", startErr)
		}
		defer func() { _ = p.Stop(context.Background()) }()

		if p.Listener() == nil || p.Listener().Addr().Network() != "tcp" {
			t.Fatalf("期望回退至 TCP 监听, got=%v", p.Listener())
		}
	})
}

// TestPlugin_StartFailureCleansUpOwnedListenerOnly 验证 Start 后续步骤发生 panic 时：
// 由 WithListenerFactory 构造的监听器会被立即关闭释放；由 WithListener 外部预注入的监听器保持未关闭状态。
func TestPlugin_StartFailureCleansUpOwnedListenerOnly(t *testing.T) {
	t.Run("WithListenerFactory 创建的监听器在 Registrar panic 时立即释放", func(t *testing.T) {
		sockPath := newTempUnixSocketPath(t, "f.sock")
		var created *trackingListener

		app := application.New(
			application.WithGraceTimeout(10*time.Millisecond),
			application.WithCleanupTimeout(100*time.Millisecond),
			application.WithShutdownTimeout(time.Second),
		)

		info, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				var lc net.ListenConfig
				ln, err := lc.Listen(ctx, "unix", sockPath)
				if err != nil {
					return nil, err
				}
				created = &trackingListener{Listener: ln}
				return created, nil
			}),
			xGrpc.WithService(func(_ context.Context, _ *grpc.Server) {
				panic("registrar boom")
			}),
		)

		if err := app.RegisterWorker(info, factory); err != nil {
			t.Fatalf("RegisterWorker 失败: %v", err)
		}

		runErr := app.Run()
		if runErr == nil {
			t.Fatal("期望 app.Run 因 Registrar panic 失败")
		}
		var hookPanic *application.HookPanicError
		if !errors.As(runErr, &hookPanic) {
			t.Fatalf("期望 HookPanicError, 得到: %v", runErr)
		}
		if created == nil || created.closeCount.Load() == 0 {
			t.Fatalf("期望 Start 清理工厂创建的监听器, closeCount=%v", created)
		}
		if _, statErr := os.Stat(sockPath); !os.IsNotExist(statErr) {
			t.Fatalf("期望 UDS socket 文件已被清理, statErr=%v", statErr)
		}
	})

	t.Run("WithListener 外部预注入监听器在 Start panic 时不被擅自关闭", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("创建外部监听器失败: %v", err)
		}
		tracked := &trackingListener{Listener: rawLn}
		defer func() { _ = tracked.Close() }()

		_, factory := xGrpc.New(
			xGrpc.WithListener(tracked),
			xGrpc.WithService(func(_ context.Context, _ *grpc.Server) {
				panic("registrar boom")
			}),
		)
		p := factory().(*xGrpc.Plugin)

		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatal("期望 Registrar panic 向外传播")
				}
			}()
			_ = p.Start(context.Background())
		}()

		if tracked.closeCount.Load() != 0 {
			t.Fatalf("Start 未完成时不得关闭外部预注入的监听器, closeCount=%d", tracked.closeCount.Load())
		}
		if p.Listener() != nil {
			t.Fatalf("Start 失败后 Listener() 必须已重置为 nil, 得到: %v", p.Listener())
		}
		if stopErr := p.Stop(context.Background()); stopErr != nil {
			t.Fatalf("未完成 Start 的 Stop 应安全返回 nil, 得到: %v", stopErr)
		}
		if tracked.closeCount.Load() != 0 {
			t.Fatalf("未完成 Start 的 Stop 也不得关闭外部预注入的监听器, closeCount=%d", tracked.closeCount.Load())
		}
	})
}

// TestPlugin_StartWithCanceledContext 验证在已取消的上下文下启动时，
// 不会调用 ListenerFactory 也不会关闭外部注入的监听器，并返回控制类错误码。
func TestPlugin_StartWithCanceledContext(t *testing.T) {
	t.Run("WithListenerFactory 不被调用", func(t *testing.T) {
		var called atomic.Int32
		_, factory := xGrpc.New(
			xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
				called.Add(1)
				return net.Listen("tcp", "127.0.0.1:0")
			}),
		)
		p := factory().(*xGrpc.Plugin)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		startErr := p.Start(ctx)
		if startErr == nil {
			t.Fatal("已取消上下文下 Start 必须失败")
		}
		if startErr.Code.Code != control.Canceled.Code {
			t.Fatalf("错误码期望 %d, 得到 %d", control.Canceled.Code, startErr.Code.Code)
		}
		if !errors.Is(startErr, context.Canceled) {
			t.Fatalf("期望保留 context.Canceled 根因, 得到: %v", startErr)
		}
		if called.Load() != 0 {
			t.Fatalf("已取消上下文下不得调用 ListenerFactory, called=%d", called.Load())
		}
	})

	t.Run("WithListener 外部监听器不被关闭", func(t *testing.T) {
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("创建监听器失败: %v", err)
		}
		tracked := &trackingListener{Listener: rawLn}
		defer func() { _ = tracked.Close() }()

		_, factory := xGrpc.New(xGrpc.WithListener(tracked))
		p := factory().(*xGrpc.Plugin)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		startErr := p.Start(ctx)
		if startErr == nil || startErr.Code.Code != control.Canceled.Code {
			t.Fatalf("期望返回 control.Canceled, 得到: %v", startErr)
		}
		if tracked.closeCount.Load() != 0 {
			t.Fatalf("取消失败不得关闭外部监听器, closeCount=%d", tracked.closeCount.Load())
		}
	})
}

// TestPlugin_ConcurrentAddrAndListenerAccess 验证启动、运行与停机并发读取 Addr/Listener 无竞态。
func TestPlugin_ConcurrentAddrAndListenerAccess(t *testing.T) {
	sockPath := newTempUnixSocketPath(t, "r.sock")
	_, factory := xGrpc.New(
		xGrpc.WithListenerFactory(func(ctx context.Context) (net.Listener, error) {
			var lc net.ListenConfig
			return lc.Listen(ctx, "unix", sockPath)
		}),
	)
	p := factory().(*xGrpc.Plugin)

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					_ = p.Addr()
					_ = p.Listener()
				}
			}
		}()
	}

	if startErr := p.Start(context.Background()); startErr != nil {
		close(done)
		wg.Wait()
		t.Fatalf("Start 失败: %v", startErr)
	}

	runDone := make(chan *apperr.Error, 1)
	go func() {
		runDone <- p.Run(context.Background())
	}()

	time.Sleep(30 * time.Millisecond)

	if stopErr := p.Stop(context.Background()); stopErr != nil {
		close(done)
		wg.Wait()
		t.Fatalf("Stop 失败: %v", stopErr)
	}
	<-runDone

	close(done)
	wg.Wait()
}
