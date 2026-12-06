package xGrpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/bamboo-services/bamboo-base-go/application/v2"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/apperr"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/control"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/ctxkey"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/env"
	"github.com/bamboo-services/bamboo-base-go/foundation/v2/logging"
	xGrpcConst "github.com/bamboo-services/bamboo-base-go/plugins/grpc/v2/constant"
	"github.com/bamboo-services/bamboo-base-go/plugins/grpc/v2/grpcresult"
	xGrpcMiddle "github.com/bamboo-services/bamboo-base-go/plugins/grpc/v2/middleware"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
)

// DefaultGRPCPluginKey 是 gRPC 插件默认的 Worker 插件标识键。
// 其默认值为 "plugin_grpc"，可在应用容器与依赖分析图中作为唯一键引用。
const DefaultGRPCPluginKey ctxkey.Key = "plugin_grpc"

// gRPC 插件生命周期与状态控制导出的错误变量。
var (
	ErrServerAlreadyStarted = errors.New("grpc: 服务已启动")               // 服务已经启动，禁止重复调用 [Plugin.Start]。
	ErrServerClosed         = errors.New("grpc: 服务已停止")               // 服务已经停止或正在关机过程中，拒绝接收入站新请求。
	ErrNoLifetimeContext    = errors.New("grpc: 缺少 lifetime context") // 缺少可信的生命周期上下文，无法完成服务启动与运行。
	ErrStopTimeout          = errors.New("grpc: 停机等待超时")              // 服务在执行优雅停机排空等待时超过了预设的超时预算。
	ErrNotStarted           = errors.New("grpc: 服务尚未启动")              // 插件尚未完成 [Plugin.Start]，服务不可用。
	ErrNilListener          = errors.New("grpc: 自定义监听器工厂返回空监听器")      // 通过 [WithListenerFactory] 注入的工厂函数在未报错时返回了 nil 监听器。
)

// normalizeLifecycleErr 按内核统一的归因顺序归一生命周期内部失败。
//
// 归一顺序与 application/errors.go 的 normalizeErr 保持一致：
//   - 原因为空或 nil 载体时返回 nil，表示没有失败；
//   - 原因链中已存在 [*apperr.Error] 时沿用其错误码与描述，并保留整条原因链；
//   - 取消与超时经 [control.Classify] 归一为控制类错误码，原生 context 哨兵继续作为根因保留；
//   - 其余普通原因按调用方给出的所属错误码兜底，原始原因链完整保留。
func normalizeLifecycleErr(code *apperr.ErrorCode, msg apperr.ErrMessage, cause error) *apperr.Error {
	if apperr.IsNil(cause) {
		return nil
	}
	if structured := apperr.Find(cause); structured != nil {
		return apperr.From(&structured.Code, structured.ErrorMessage, cause)
	}
	if classified := control.Classify(cause, control.PhaseOperation); classified != nil {
		return apperr.New(&classified.Code, msg, cause)
	}
	return apperr.From(code, msg, cause)
}

// joinLifecycleErrs 聚合多个生命周期失败结果。
//
// 没有有效成员时返回 nil（真正的 nil 指针），只有一个成员时原样返回；
// 多个成员时最外层错误使用 [apperr.FrameworkMultipleFailures]（50020），
// 全部成员按入参顺序保留为根因，可经 errors.Is 与 errors.As 逐个遍历。
func joinLifecycleErrs(errs ...*apperr.Error) *apperr.Error {
	kept := make([]*apperr.Error, 0, len(errs))
	for _, appErr := range errs {
		if appErr != nil {
			kept = append(kept, appErr)
		}
	}

	switch len(kept) {
	case 0:
		return nil
	case 1:
		return kept[0]
	}
	return apperr.Join(apperr.FrameworkMultipleFailures, "多个生命周期阶段失败", kept...)
}

// ServiceRegistrar 是业务向 [grpc.Server] 挂载 gRPC Service 定义的回调函数。
//
// 该函数在 [Plugin.Start] 阶段被执行，入参 ctx 为启动阶段的上下文，
// s 为已初始化拦截器链的原生 [grpc.Server] 实例。业务应当在此回调中调用
// protobuf 编译器生成的 RegisterXxxServer 方法。回调中不应启动长驻循环或阻塞操作。
type ServiceRegistrar func(ctx context.Context, s *grpc.Server)

// ListenerFactory 是在 [Plugin.Start] 阶段按需惰性构造底层 [net.Listener] 的工厂函数。
//
// 通过 [WithListenerFactory] 注入本回调后，网络监听器的创建被推迟至启动阶段执行，
// 从而在 [New] 构造期严格保持零网络 I/O 约束。适用于 Unix Domain Socket、TLS 监听、
// 多路复用虚拟监听（如 yamux）或依赖启动上下文动态解析监听地址的场景。
type ListenerFactory func(ctx context.Context) (net.Listener, error)

// Option 为 gRPC 插件的函数式配置项。
//
// 传入 [New] 用于在构造期定制监听方式、依赖项、拦截器与日志器。
// nil 选项函数在执行时会被安全忽略。
type Option func(*config)

type config struct {
	addr               string
	listener           net.Listener
	listenerFactory    ListenerFactory
	key                ctxkey.Key
	name               string
	requires           []ctxkey.Key
	registrars         []ServiceRegistrar
	logger             *logging.Logger
	serverOptions      []grpc.ServerOption
	unaryInterceptors  []grpc.UnaryServerInterceptor
	streamInterceptors []grpc.StreamServerInterceptor
	middlewareRegistry *xGrpcMiddle.Registry
	reflectionEnabled  bool
	reflectionSet      bool
}

// WithAddr 设置 gRPC 服务的 TCP 网络监听地址（例如 ":9090" 或 "127.0.0.1:0"）。
//
// 显式传入非空字符串时优先采用；未显式指定或传入空字符串时，
// 默认从环境变量 GRPC_PORT 读取端口数值（缺省或非法端口范围时回退为 1119），
// 并最终拼接为 ":<port>" 格式的监听地址。
//
// 监听方式优先级为：[WithListenerFactory] > [WithListener] > [WithAddr]。
// 当同时配置了 [WithListenerFactory] 或 [WithListener] 时，本选项的 TCP 地址将被忽略。
func WithAddr(addr string) Option {
	return func(c *config) {
		if addr != "" {
			c.addr = addr
		}
	}
}

// WithListener 注入一个由调用方预创建好的自定义 [net.Listener]（如 Unix Domain Socket、
// TLS Listener 或 yamux 虚拟监听器）。
//
// 若传入 nil，该选项将被安全忽略。监听方式优先级为：[WithListenerFactory] > [WithListener] > [WithAddr]。
//
// 生命周期与所有权语义：
//   - 当 [Plugin.Start] 成功完成后，插件接管该监听器的生命周期，并在 [Plugin.Stop] 阶段负责关闭
//     （关闭时自动忽略 [net.ErrClosed]，自定义监听器应保证 Close 幂等或返回 [net.ErrClosed]）；
//   - 若 [Plugin.Start] 未调用，或在启动完成前因错误或 panic 中止，插件不会关闭该外部注入的监听器；
//   - 由于单个 [net.Listener] 不可重复关闭或跨实例复用，本选项面向单实例场景；
//     若需遵守构造期零网络 I/O 约束或支持多实例工厂复用，建议优先使用 [WithListenerFactory]。
func WithListener(ln net.Listener) Option {
	return func(c *config) {
		if ln != nil {
			c.listener = ln
		}
	}
}

// WithListenerFactory 注册在 [Plugin.Start] 阶段惰性构造 [net.Listener] 的工厂函数。
//
// 若传入 nil，该选项将被安全忽略。监听方式优先级为：[WithListenerFactory] > [WithListener] > [WithAddr]。
//
// 生命周期与错误归一语义：
//   - 工厂函数仅在 [Plugin.Start] 阶段执行一次，构造期（[New]）不执行任何网络 I/O；
//   - 若工厂返回错误，[Plugin.Start] 会通过统一的生命周期错误归一逻辑转换错误
//     （保留 [*apperr.Error]、按控制类归一取消/超时、其余归入 [grpcresult.InternalError] 并保留根因），
//     若工厂同时返回了非空监听器则立即关闭以防泄漏；
//   - 若工厂在未返回错误时返回了 nil 监听器，[Plugin.Start] 返回错误码 [grpcresult.InternalError]
//     且以 [ErrNilListener] 为根因的统一错误；
//   - 若工厂创建成功但启动后续步骤（如 [ServiceRegistrar]）发生异常或 panic，
//     [Plugin.Start] 会立即关闭该监听器释放底层资源。
func WithListenerFactory(fn ListenerFactory) Option {
	return func(c *config) {
		if fn != nil {
			c.listenerFactory = fn
		}
	}
}

// WithKey 设置 gRPC 插件在应用容器中的唯一标识 [ctxkey.Key]。
//
// 仅当传入的 k 通过 [ctxkey.Key.IsValid] 校验时生效；若 k 非法或未调用，
// 插件保持默认的 [DefaultGRPCPluginKey]。
func WithKey(k ctxkey.Key) Option {
	return func(c *config) {
		if k.IsValid() {
			c.key = k
		}
	}
}

// WithName 设置 gRPC 插件的人类可读名称。
//
// 仅当传入非空字符串时生效；若未调用或传入空值，默认为 "GRPCWorker"。
func WithName(name string) Option {
	return func(c *config) {
		if name != "" {
			c.name = name
		}
	}
}

// WithRequires 追加 gRPC 插件所依赖的组件上下文键列表。
//
// 声明的键将被注册到 [application.PluginInfo.Requires] 中，
// 供应用容器在拓扑排序阶段执行依赖就绪检查。
func WithRequires(keys ...ctxkey.Key) Option {
	return func(c *config) {
		c.requires = append(c.requires, keys...)
	}
}

// WithService 注册 gRPC 服务挂载回调。
//
// 业务通过传入 [ServiceRegistrar] 函数将生成的 gRPC 服务绑定到内部 Server 上。
// 传入 nil 时将被安全忽略；支持多次调用以追加多个服务挂载函数。
func WithService(fn ServiceRegistrar) Option {
	return func(c *config) {
		if fn != nil {
			c.registrars = append(c.registrars, fn)
		}
	}
}

// WithLogger 设置显式传入的日志记录器实例。
//
// 插件将基于该日志器派生名为 "GRPC" 的子日志器，用于输出未预期 Panic
// 或内部系统错误的结构化日志。若未注入或传入 nil，插件在异常时静默不记录日志。
func WithLogger(logger *logging.Logger) Option {
	return func(c *config) {
		c.logger = logger
	}
}

// WithServerOptions 追加原生 [grpc.ServerOption] 选项。
//
// 追加的选项将在创建 [grpc.Server] 时生效，排在框架内置拦截器链选项之后。
func WithServerOptions(opts ...grpc.ServerOption) Option {
	return func(c *config) {
		c.serverOptions = append(c.serverOptions, opts...)
	}
}

// WithUnaryInterceptors 追加自定义一元拦截器。
//
// 追加的拦截器将被编排在框架入口桥接拦截器（负责准入、追踪、桥接与 Panic 恢复）之后，
// 依次形成洋葱模型调用链。
func WithUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(c *config) {
		c.unaryInterceptors = append(c.unaryInterceptors, interceptors...)
	}
}

// WithStreamInterceptors 追加自定义流式拦截器。
//
// 追加的拦截器将被编排在框架流式入口桥接拦截器之后，依次形成洋葱模型调用链。
func WithStreamInterceptors(interceptors ...grpc.StreamServerInterceptor) Option {
	return func(c *config) {
		c.streamInterceptors = append(c.streamInterceptors, interceptors...)
	}
}

// WithMiddlewareRegistry 设置实例独享的服务级中间件注册表。
//
// 传入的 [xGrpcMiddle.Registry] 会在构造工厂中执行深拷贝快照，
// 确保每个插件实例拥有独立的中间件存储，避免并发修改冲突。若传入 nil，
// 插件将自动创建一份空的注册表。
func WithMiddlewareRegistry(reg *xGrpcMiddle.Registry) Option {
	return func(c *config) {
		c.middlewareRegistry = reg
	}
}

// WithReflection 配置是否启用 gRPC 反射服务。
//
// 显式传入 true 时在服务启动后通过 [reflection.Register] 注册反射服务；
// 若未显式调用本选项，插件在启动时将尝试从环境变量 GRPC_REFLECTION 解析布尔值配置，
// 若环境变量未配置或解析失败则默认关闭反射服务。
func WithReflection(enabled bool) Option {
	return func(c *config) {
		c.reflectionEnabled = enabled
		c.reflectionSet = true
	}
}

// requestGate 控制运行期请求准入与处理中调用的统计追踪。
// 同一锁内判定准入并累加计数，严防并发 Add/Wait 竞态。
type requestGate struct {
	mu       sync.Mutex
	closed   bool
	inflight int
	cond     *sync.Cond
}

func newRequestGate() *requestGate {
	g := &requestGate{}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *requestGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.inflight++
	return true
}

func (g *requestGate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inflight--
	if g.inflight <= 0 {
		g.cond.Broadcast()
	}
}

func (g *requestGate) closeGate() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	if g.inflight <= 0 {
		g.cond.Broadcast()
	}
}

func (g *requestGate) waitDrained(ctx context.Context) *apperr.Error {
	g.mu.Lock()
	if g.inflight == 0 {
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()

	done := make(chan struct{})
	go func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		for g.inflight > 0 {
			g.cond.Wait()
		}
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		if ctxErr := ctx.Err(); ctxErr != nil {
			return normalizeLifecycleErr(grpcresult.InternalError, "排空在途请求被中断", ctxErr)
		}
		return apperr.New(grpcresult.InternalError, "排空在途请求被中断")
	}
}

// wrappedServerStream 封装 grpc.ServerStream，重写 Context() 返回桥接上下文。
type wrappedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (w *wrappedServerStream) Context() context.Context {
	return w.ctx
}

// Plugin 实现 [application.RunnablePlugin] 接口，作为长驻的 gRPC Worker 插件。
//
// 负责维护 gRPC 服务端的生命周期管理、端口监听、请求准入控制以及优雅关机。
// 实例由 [New] 导出的工厂函数创建，其生命周期受应用状态机编排控制。
type Plugin struct {
	cfg config

	stateMu  sync.RWMutex
	starting bool
	started  bool

	server   *grpc.Server
	listener net.Listener

	gate        *requestGate
	forceCtx    context.Context
	cancelForce context.CancelFunc

	lifetimeCtx context.Context
	lifetimeMu  sync.RWMutex

	stopOnce sync.Once
	stopErr  *apperr.Error
	doneChan chan struct{}

	namedLog *logging.LogNamedLogger

	// 私有中间件注册表快照
	mdRegistry *xGrpcMiddle.Registry
}

// resolveGRPCAddr 解析 gRPC 监听地址。
// 若显式配置了非空地址则原样返回；否则读取环境变量 env.GrpcPort，
// 默认端口为 1119，若无法解析或非有效端口范围 (<=0 或 >65535) 则回退为 1119，最终返回 ":<port>"。
func resolveGRPCAddr(configured string) string {
	if configured != "" {
		return configured
	}
	port := 1119
	if val, ok := env.Lookup(env.GrpcPort); ok {
		if parsedPort, err := val.Int(); err == nil && parsedPort >= 1 && parsedPort <= 65535 {
			port = parsedPort
		}
	}
	return ":" + strconv.Itoa(port)
}

// New 创建 gRPC 插件并返回其注册信息 [application.PluginInfo] 与构造工厂函数。
//
// 函数在构造期仅完成配置项合并、校验与切片深拷贝快照，不执行任何端口绑定、
// 网络监听或后台任务。返回的工厂函数每次调用都会创建全新的 [Plugin] 实例，
// 确保中间件注册表及准入控制状态完全隔离。
func New(opts ...Option) (application.PluginInfo, func() application.RunnablePlugin) {
	cfg := config{
		addr: "",
		key:  DefaultGRPCPluginKey,
		name: "GRPCWorker",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// 选项切片深拷贝快照，防止外部修改复用
	cfgSnapshot := config{
		addr:               cfg.addr,
		listener:           cfg.listener,
		listenerFactory:    cfg.listenerFactory,
		key:                cfg.key,
		name:               cfg.name,
		requires:           append([]ctxkey.Key(nil), cfg.requires...),
		registrars:         append([]ServiceRegistrar(nil), cfg.registrars...),
		logger:             cfg.logger,
		serverOptions:      append([]grpc.ServerOption(nil), cfg.serverOptions...),
		unaryInterceptors:  append([]grpc.UnaryServerInterceptor(nil), cfg.unaryInterceptors...),
		streamInterceptors: append([]grpc.StreamServerInterceptor(nil), cfg.streamInterceptors...),
		reflectionEnabled:  cfg.reflectionEnabled,
		reflectionSet:      cfg.reflectionSet,
	}
	if cfg.middlewareRegistry != nil {
		cfgSnapshot.middlewareRegistry = cfg.middlewareRegistry.Clone()
	} else {
		cfgSnapshot.middlewareRegistry = xGrpcMiddle.NewRegistry()
	}

	info := application.PluginInfo{
		Key:      cfgSnapshot.key,
		Name:     cfgSnapshot.name,
		Mode:     application.ModeWorker,
		Requires: cfgSnapshot.requires,
	}

	factory := func() application.RunnablePlugin {
		p := &Plugin{
			cfg:      cfgSnapshot,
			gate:     newRequestGate(),
			doneChan: make(chan struct{}),
		}
		if cfgSnapshot.middlewareRegistry != nil {
			p.mdRegistry = cfgSnapshot.middlewareRegistry.Clone()
		} else {
			p.mdRegistry = xGrpcMiddle.NewRegistry()
		}
		if cfgSnapshot.logger != nil {
			p.namedLog = cfgSnapshot.logger.WithName("GRPC")
		}
		return p
	}

	return info, factory
}

// Addr 返回已分配或配置的监听地址字符串。
//
// 地址解析遵循以下规则：
//   - 若服务已通过 [Plugin.Start] 获取监听器，返回底层监听器的实际地址字符串（如 "127.0.0.1:9090" 或 Unix Socket 路径）；
//   - 若服务尚未启动但配置了 [WithListenerFactory]，因监听器在启动阶段才惰性构造，此时返回空字符串；
//   - 若服务尚未启动但通过 [WithListener] 注入了监听器，返回注入监听器的地址字符串；
//   - 其余情况返回经过默认规则解析后的 TCP 监听地址配置（例如 ":1119"）。
//
// 该方法可并发安全调用。
func (p *Plugin) Addr() string {
	p.stateMu.RLock()
	ln := p.listener
	p.stateMu.RUnlock()
	if ln != nil {
		if addr := ln.Addr(); addr != nil {
			return addr.String()
		}
		return ""
	}
	if p.cfg.listenerFactory != nil {
		return ""
	}
	if p.cfg.listener != nil {
		if addr := p.cfg.listener.Addr(); addr != nil {
			return addr.String()
		}
		return ""
	}
	return resolveGRPCAddr(p.cfg.addr)
}

// Listener 返回插件当前持有的底层 [net.Listener] 只读引用。
//
// 在 [Plugin.Start] 获取监听器之前返回 nil；启动成功后返回实际承载 gRPC 服务流量的监听器
// （可能来自 [WithListenerFactory]、[WithListener] 或默认 TCP 监听）。
// 调用方可通过返回的监听器获取完整的 [net.Addr]（包含网络协议与地址），但不应绕过插件生命周期直接关闭该监听器。
// 该方法可并发安全调用。
func (p *Plugin) Listener() net.Listener {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.listener
}

// acquireListener 按优先级获取或构造底层网络监听器。
//
// 优先级从高到低依次为：[WithListenerFactory] > [WithListener] > [WithAddr]（默认 TCP 监听）。
// 返回值 owned 为 true 表示监听器由本次 Start 主动构造，若启动后续步骤失败或发生 panic，
// 需由 [Plugin.Start] 负责立即关闭回收；owned 为 false 表示监听器由调用方经 [WithListener] 预创建注入，
// 仅在 Start 成功后才交由插件托管并在 [Plugin.Stop] 中关闭。
func (p *Plugin) acquireListener(ctx context.Context) (net.Listener, bool, *apperr.Error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, false, normalizeLifecycleErr(grpcresult.InternalError, "启动监听前上下文已取消或超时", err)
		}
	}

	if p.cfg.listenerFactory != nil {
		ln, err := p.cfg.listenerFactory(ctx)
		if err != nil {
			if ln != nil {
				_ = ln.Close()
			}
			return nil, false, normalizeLifecycleErr(grpcresult.InternalError, "创建自定义监听器失败", err)
		}
		if ln == nil {
			return nil, false, apperr.From(grpcresult.InternalError, "自定义监听器工厂返回空监听器", ErrNilListener)
		}
		return ln, true, nil
	}

	if p.cfg.listener != nil {
		return p.cfg.listener, false, nil
	}

	targetAddr := resolveGRPCAddr(p.cfg.addr)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", targetAddr)
	if err != nil {
		return nil, false, normalizeLifecycleErr(grpcresult.InternalError, apperr.ErrMessage("监听地址 "+targetAddr+" 失败"), err)
	}
	return ln, true, nil
}

// Start 完成监听器获取、Server 初始化、私有拦截器装配与业务 Service 挂载。
//
// 启动逻辑依循以下顺序执行：
//  1. 状态检查：若服务正在启动或已完成启动，返回以 [ErrServerAlreadyStarted] 为根因、
//     错误码为 [grpcresult.InvalidState] 的统一错误，且不影响既有运行态监听器；
//  2. 监听器获取：按 [WithListenerFactory] > [WithListener] > [WithAddr]（默认 TCP）优先级获取 [net.Listener]；
//  3. 强制上下文派生：从传入的 ctx 中提取应用级 Force 取消分支，用于超时强杀联动；
//  4. 拦截器组装：依次将框架内置入口桥接拦截器与自定义拦截器拼接成链；
//  5. Server 初始化：创建原生 [grpc.Server] 并依次执行已注册的 [ServiceRegistrar]；
//  6. 反射注册：若配置或环境变量开启反射，则通过 [reflection.Register] 挂载反射服务。
//
// 若启动过程中遇到上下文取消、监听器构造失败或业务注册回调 panic，将立即触发内部清理：
// 由本次 Start 主动创建的监听器（来自 [WithListenerFactory] 或默认 TCP 监听）会被立即关闭，
// 经 [WithListener] 外部预注入的监听器则保持原状交还调用方；失败错误经统一归一逻辑返回，底层错误继续作为根因保留。
func (p *Plugin) Start(ctx context.Context) *apperr.Error {
	p.stateMu.Lock()
	if p.started || p.starting {
		p.stateMu.Unlock()
		return apperr.From(grpcresult.InvalidState, "服务已启动，禁止重复启动", ErrServerAlreadyStarted)
	}
	p.starting = true
	p.stateMu.Unlock()

	startSucceeded := false
	var createdListener net.Listener
	defer func() {
		if startSucceeded {
			return
		}
		p.stateMu.Lock()
		p.starting = false
		p.listener = nil
		p.server = nil
		cancelForce := p.cancelForce
		p.cancelForce = nil
		p.forceCtx = nil
		p.stateMu.Unlock()

		if cancelForce != nil {
			cancelForce()
		}
		if createdListener != nil {
			_ = createdListener.Close()
		}
	}()

	// 按优先级获取或构造网络监听器
	ln, owned, listenErr := p.acquireListener(ctx)
	if listenErr != nil {
		return listenErr
	}
	if owned {
		createdListener = ln
	}

	// 派生实例私有的强制取消分支
	forceCtx, cancelForce := context.WithCancel(application.ForceContext(ctx))

	p.stateMu.Lock()
	p.forceCtx = forceCtx
	p.cancelForce = cancelForce
	p.listener = ln
	p.stateMu.Unlock()

	// 构建实例私有的一元与流式拦截器链
	unaryChain := []grpc.UnaryServerInterceptor{
		p.unaryBridgeInterceptor(),
	}
	unaryChain = append(unaryChain, p.cfg.unaryInterceptors...)

	streamChain := []grpc.StreamServerInterceptor{
		p.streamBridgeInterceptor(),
	}
	streamChain = append(streamChain, p.cfg.streamInterceptors...)

	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(unaryChain...),
		grpc.ChainStreamInterceptor(streamChain...),
	}
	serverOpts = append(serverOpts, p.cfg.serverOptions...)

	srv := grpc.NewServer(serverOpts...)
	p.stateMu.Lock()
	p.server = srv
	p.stateMu.Unlock()

	// 注册业务 Service
	for _, reg := range p.cfg.registrars {
		if reg != nil {
			reg(ctx, srv)
		}
	}

	enabled := p.cfg.reflectionEnabled
	if !p.cfg.reflectionSet {
		if val, ok := env.Lookup(env.GrpcReflection); ok {
			if b, err := val.Bool(); err == nil {
				enabled = b
			} else {
				enabled = false
			}
		} else {
			enabled = false
		}
	}
	if enabled {
		reflection.Register(srv)
	}

	p.stateMu.Lock()
	p.started = true
	p.starting = false
	p.stateMu.Unlock()
	startSucceeded = true

	return nil
}

// Run 封存应用生命周期上下文并阻塞运行 gRPC 服务监听。
//
// 调用方传入由应用容器注入的可信 lifetimeCtx。若在未成功执行 [Plugin.Start]
// 之前直接调用本方法，将返回错误码 [grpcresult.ServiceUnavailable] 的统一错误，
// 并以 [ErrNotStarted] 作为根因。
//
// 该方法会持续阻塞在底层 [grpc.Server.Serve] 上，直到服务被正常关闭或外部强制终止。
// 若服务因 [grpc.ErrServerStopped] 退出，本方法正常返回 nil，不视作异常；
// 其余非预期的退出原因归一为错误码 [grpcresult.InternalError] 的统一错误，底层错误继续作为根因保留。
func (p *Plugin) Run(lifetimeCtx context.Context) *apperr.Error {
	p.stateMu.RLock()
	started := p.started
	srv := p.server
	ln := p.listener
	p.stateMu.RUnlock()
	if !started || srv == nil || ln == nil {
		return apperr.From(grpcresult.ServiceUnavailable, "服务未完成 Start 即调用 Run", ErrNotStarted)
	}

	p.lifetimeMu.Lock()
	p.lifetimeCtx = lifetimeCtx
	p.lifetimeMu.Unlock()

	err := srv.Serve(ln)
	if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return normalizeLifecycleErr(grpcresult.InternalError, "gRPC 服务监听循环异常退出", err)
	}
	return nil
}

// Quiesce 执行入站关闸操作。
//
// 该方法通过内部准入闸门关闭新请求准入（随后到达的 RPC 请求将立即被桥接拦截器拒绝并返回
// 包含 [grpcresult.ServiceUnavailable] 的状态错误），但不会调用 Stop，不会打断正在处理中的请求，
// 也不分配新的停机超时预算。此方法可并发幂等调用。
func (p *Plugin) Quiesce(ctx context.Context) *apperr.Error {
	p.gate.closeGate()
	return nil
}

// Stop 执行真实的 gRPC 优雅关机流程。
//
// 该方法具备并发幂等性（内部由 [sync.Once] 保护）：
//  1. 关闭新请求准入闸门；
//  2. 在独立的私有 goroutine 中触发原生 [grpc.Server.GracefulStop]；
//  3. 同时监控传入 ctx 的超时/取消信号与应用的强制停止信号（forceCtx）：若超时或收到 Force，
//     立即调用 [grpc.Server.Stop] 强制中断底层网络连接；
//  4. 核心保障：无超时等待飞行中的所有 Handler 与 Stream 完全排空（waitDrained），
//     绝不因外部 ctx 截止而假返回或提前释放底层资源；
//  5. 显式关闭已托管的 listener（自动忽略 [net.ErrClosed]）并返回汇总的关闭错误。
func (p *Plugin) Stop(ctx context.Context) *apperr.Error {
	p.stopOnce.Do(func() {
		p.stopErr = p.doStop(ctx)
		close(p.doneChan)
	})
	<-p.doneChan
	return p.stopErr
}

func (p *Plugin) doStop(ctx context.Context) (stopReason *apperr.Error) {
	p.stateMu.RLock()
	srv := p.server
	ln := p.listener
	forceCtx := p.forceCtx
	cancelForce := p.cancelForce
	p.stateMu.RUnlock()

	defer func() {
		if cancelForce != nil {
			cancelForce()
		}
	}()

	if srv == nil {
		if ln != nil {
			if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				stopReason = normalizeLifecycleErr(grpcresult.InternalError, "关闭监听器失败", err)
			}
		}
		return stopReason
	}

	// 1. 关闭新请求准入
	p.gate.closeGate()

	// 2. 在独立私有 goroutine 中触发 GracefulStop
	gracefulDone := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(gracefulDone)
	}()

	// 3. 监控超时或取消通知
	var forceDone <-chan struct{}
	if forceCtx != nil {
		forceDone = forceCtx.Done()
	}
	select {
	case <-gracefulDone:
		// 正常排空结束
	case <-ctx.Done():
		stopReason = normalizeLifecycleErr(grpcresult.InternalError, "停机等待被取消或超时", ctx.Err())
		srv.Stop()
	case <-forceDone:
		// App 正常 Force 信号不作为 stopReason 失败错误
		srv.Stop()
	}

	// 4. 触发强制取消，确保接入此 forceCtx 的底层调用收到取消
	if cancelForce != nil {
		cancelForce()
	}

	// 等待 GracefulStop 流程真正退出（若被 Stop 打断，GracefulStop 会随之返回）
	<-gracefulDone

	// 5. 关键：真实等待所有飞行中 Handler/Stream 退出，不因 ctx 截止假返回释放
	// 使用无超时的等待，确保 Handler 完全结束才释放底层资源
	drainErr := p.gate.waitDrained(context.Background())
	if drainErr != nil && stopReason == nil {
		stopReason = normalizeLifecycleErr(grpcresult.InternalError, "排空在途请求失败", drainErr)
	}

	// 6. 显式关闭 listener（未 Serve 的 listener 不被 Server.GracefulStop 管理，幂等忽略 net.ErrClosed）
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			stopReason = joinLifecycleErrs(stopReason, normalizeLifecycleErr(grpcresult.InternalError, "关闭监听器失败", err))
		}
	}

	return stopReason
}

func (p *Plugin) getLifetimeCtx() context.Context {
	p.lifetimeMu.RLock()
	defer p.lifetimeMu.RUnlock()
	return p.lifetimeCtx
}

func (p *Plugin) getForceCtx() context.Context {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.forceCtx
}

// extractRequestUUID 从元数据提取或生成 UUID。
func extractRequestUUID(ctx context.Context) string {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get(xGrpcConst.MetadataRequestUUID.String()); len(vals) > 0 && vals[0] != "" {
			return vals[0]
		}
	}
	return uuid.NewString()
}

// normalizeRPCError 按 spec/0003 R12 契约对 RPC 调用产生的 error 执行协议边界转换：
// 1. nil / typed-nil / codes.OK 原样返回 nil；
// 2. 链内含 *apperr.Error 转为 grpcresult.ToStatusError；
// 3. context.Canceled / context.DeadlineExceeded 转为对应控制码与固定安全文案，并附带 BaseResponse；
// 4. 合法非 OK 原生 gRPC status 保留原状态、显式文案与原 Details，缺 BaseResponse 时补齐单个兼容信封；
// 5. 其余普通未知 error 记录内部日志并返回 GRPC_INTERNAL_ERROR（50011）安全 status 错误。
func (p *Plugin) normalizeRPCError(ctx context.Context, err error) error {
	return grpcresult.NormalizeToStatusError(
		ctx,
		err,
		control.PhaseOperation,
		func(unknown error) {
			if p.namedLog != nil {
				p.namedLog.Error(ctx, fmt.Sprintf("gRPC 调用未预期内部错误: %v", unknown))
			}
		},
		func(reason string) {
			if p.namedLog != nil {
				p.namedLog.Warn(ctx, reason)
			}
		},
	)
}

// unaryBridgeInterceptor 实现一元调用的入口桥接：准入关卡、生命周期挂载、时间/追踪注入、
// ForceContext 取消通知级联、安全 panic 捕获与 grpcresult 错误转换。
func (p *Plugin) unaryBridgeInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		if !p.gate.enter() {
			return nil, grpcresult.ToStatusError(ctx, apperr.New(grpcresult.ServiceUnavailable, "服务不可用或正在关机", ErrServerClosed))
		}
		defer p.gate.leave()

		// 派生可被本插件 Force 取消的 RPC 上下文分支
		rpcCtx, cancelRPC := context.WithCancel(ctx)
		defer cancelRPC()

		if forceCtx := p.getForceCtx(); forceCtx != nil {
			stopAfterFunc := context.AfterFunc(forceCtx, cancelRPC)
			defer stopAfterFunc()
		}

		// 注入请求起始时间
		rpcCtx = context.WithValue(rpcCtx, ctxkey.UserStartTimeKey, time.Now())

		// 提取/生成 RequestID
		reqUUID := extractRequestUUID(rpcCtx)
		rpcCtx = context.WithValue(rpcCtx, ctxkey.RequestKey, reqUUID)

		// 写回响应 Header/Trailer
		trailerMD := metadata.Pairs(xGrpcConst.TrailerRequestUUID.String(), reqUUID)
		_ = grpc.SetHeader(rpcCtx, trailerMD)
		_ = grpc.SetTrailer(rpcCtx, trailerMD)

		// 挂入应用容器与可信 Worker 身份
		lifetime := p.getLifetimeCtx()
		bridgedCtx := application.BridgeRequest(rpcCtx, lifetime, reqUUID)

		// 拦截 panic，安全转换为 gRPC status 错误，绝不泄露敏感堆栈
		defer func() {
			if r := recover(); r != nil {
				if p.namedLog != nil {
					p.namedLog.Error(bridgedCtx, fmt.Sprintf("gRPC 一元调用发生 panic: %v", r))
				}
				panicErr := apperr.New(grpcresult.InternalError, "系统内部异常", fmt.Errorf("panic: %v", r))
				resp = nil
				err = grpcresult.ToStatusError(bridgedCtx, panicErr)
			}
		}()

		// 检查私有中间件
		serviceName := xGrpcMiddle.ExtractServiceName(info.FullMethod)
		mws := p.mdRegistry.LookupUnary(serviceName)

		if len(mws) > 0 {
			curr := handler
			for i := len(mws) - 1; i >= 0; i-- {
				mw := mws[i]
				next := curr
				curr = func(c context.Context, r any) (any, error) {
					return mw(c, r, info, next)
				}
			}
			resp, err = curr(bridgedCtx, req)
		} else {
			resp, err = handler(bridgedCtx, req)
		}

		if err != nil {
			if normErr := p.normalizeRPCError(bridgedCtx, err); normErr != nil {
				return nil, normErr
			}
		}
		if resp == nil {
			return nil, grpcresult.ToStatusError(bridgedCtx, apperr.New(grpcresult.ResponseMissing, "没有正常输出信息或报错信息，请检查代码逻辑「开发者错误」"))
		}

		return resp, nil
	}
}

// streamBridgeInterceptor 实现流式调用的入口桥接：准入关卡、生命周期挂载、时间/追踪注入、
// ForceContext 取消通知级联、安全 panic 捕获与 ServerStream.Context() 封装。
func (p *Plugin) streamBridgeInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		if !p.gate.enter() {
			return grpcresult.ToStatusError(ss.Context(), apperr.New(grpcresult.ServiceUnavailable, "服务不可用或正在关机", ErrServerClosed))
		}
		defer p.gate.leave()

		rawCtx := ss.Context()
		rpcCtx, cancelRPC := context.WithCancel(rawCtx)
		defer cancelRPC()

		if forceCtx := p.getForceCtx(); forceCtx != nil {
			stopAfterFunc := context.AfterFunc(forceCtx, cancelRPC)
			defer stopAfterFunc()
		}

		rpcCtx = context.WithValue(rpcCtx, ctxkey.UserStartTimeKey, time.Now())
		reqUUID := extractRequestUUID(rpcCtx)
		rpcCtx = context.WithValue(rpcCtx, ctxkey.RequestKey, reqUUID)

		trailerMD := metadata.Pairs(xGrpcConst.TrailerRequestUUID.String(), reqUUID)
		_ = ss.SetHeader(trailerMD)
		ss.SetTrailer(trailerMD)

		lifetime := p.getLifetimeCtx()
		bridgedCtx := application.BridgeRequest(rpcCtx, lifetime, reqUUID)

		wrapped := &wrappedServerStream{
			ServerStream: ss,
			ctx:          bridgedCtx,
		}

		defer func() {
			if r := recover(); r != nil {
				if p.namedLog != nil {
					p.namedLog.Error(bridgedCtx, fmt.Sprintf("gRPC 流式调用发生 panic: %v", r))
				}
				panicErr := apperr.New(grpcresult.InternalError, "系统内部异常", fmt.Errorf("panic: %v", r))
				err = grpcresult.ToStatusError(bridgedCtx, panicErr)
			}
		}()

		serviceName := xGrpcMiddle.ExtractServiceName(info.FullMethod)
		mws := p.mdRegistry.LookupStream(serviceName)

		if len(mws) > 0 {
			curr := handler
			for i := len(mws) - 1; i >= 0; i-- {
				mw := mws[i]
				next := curr
				curr = func(s any, stream grpc.ServerStream) error {
					return mw(s, stream, info, next)
				}
			}
			err = curr(srv, wrapped)
		} else {
			err = handler(srv, wrapped)
		}

		return p.normalizeRPCError(bridgedCtx, err)
	}
}
