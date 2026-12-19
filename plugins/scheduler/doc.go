// Package scheduler 提供纯 Go 零 CGO 的单 Worker 周期核对调度器插件。
//
// 本包面向 Bamboo Base Go v2 应用运行时内核，采用「单个常驻 Worker 周期串行核对 +
// 多业务 Component 按需动态激活 + 有界观察协程池」的架构：
//
//   - 单 Worker 周期核对：默认每 5 秒（[DefaultPollInterval]）读取当前墙钟，
//     串行调用 [Source.ClaimDue] 认领到期项，不为每条计划创建独立定时器；
//     当核对耗时跨过多个节拍时自动合并为一次最新墙钟核对，绝不并发重入或补放过期 tick。
//   - 动态激活与观察解耦：核对认领成功后，以 Worker 运行期上下文调用
//     [application.Activator.Activate] 并通过 [application.WithPayload] 注入只读 [Fire] 载荷；
//     每个已接纳实例交由独立有界观察协程调用 [application.RunHandle.Wait]，
//     取得真实终态后回调 [Source.Record]，慢业务组件不会阻塞其他可用槽位的按期核对。
//   - 统一时间规则与预览：提供 [At]、[Every]、[Cron] 与 [CronByZone] 四类构造入口，
//     预览函数 [Preview] 与运行时游标推进共用同一 [Rule.Next] 实现；
//     Cron 规则严格限定 5 段（分、时、日、月、周）并分离 IANA 时区，
//     拒绝 6 段秒级表达式、内嵌 CRON_TZ=/TZ= 及 @every/@daily 等描述符。
//   - 默认纯内存模式与可扩展存储源：未注入自定义 [Source] 时自动使用纯内存 [MemorySource]，
//     零 SQLite 或业务耦合；需要持久化与崩溃对账的宿主可实现 [Source] 与可选 [Reconciler]。
//
// # 典型用法
//
// 在应用装配阶段调用 [Register] 一次性完成校验、静态目标组件注册与调度 Worker 注册：
//
//	rule, err := scheduler.Every(2*time.Minute, time.Now().UTC())
//	if err != nil {
//		return err
//	}
//	handle, err := scheduler.Register(app, scheduler.Config{
//		PollInterval: 5 * time.Second,
//		Jobs: []scheduler.Job{
//			{
//				ID:        "refresh_cache",
//				Rule:      rule,
//				TargetKey: "cache_refresher",
//				Factory:   newCacheRefresher,
//			},
//		},
//	})
//	if err != nil {
//		return err
//	}
//	_ = handle // 可按需调用 handle.Wakeup() 提前唤醒核对循环
//
// # 停机与并发安全
//
// 调度 Worker 严格遵守宿主应用停机预算：
//
//   - [Plugin.Quiesce] 原子关闭新任务认领闸门，并等待在途观察协程在排空窗口内完成回写；
//   - [Plugin.Stop] 幂等中止核对循环、停止节拍器并等待资源清理，不叠加硬编码长超时；
//   - 单个业务组件失败或偶发 [Source.ClaimDue] 异常仅记录告警日志，
//     不会导致调度 Worker 提前退出或触发宿主应用异常关机。
package scheduler
