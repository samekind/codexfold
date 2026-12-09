# 范围：按文件管理折叠对象，常驻服务不再读取 Codex 数据库（2026-11-26）

参与方：Claude（Opus 5.5，实现者）、Codex（GPT-6.2 Astra）、Gemini 4 Carbon。三方都只读评审，以本文为准。

## 为什么做

2026-11-19 的事故：Codex 在压缩上下文、编辑、回退、分叉时会新建续写文件 `rollout-<t>-<thread>_<new>.jsonl`。常驻服务读了 Codex 的 `state_5.sqlite`，把折叠对话搬到这个新路径上，结果出现 EIO、"thread not found"，写入也落进了错误的文件。当时上线的是窄修复 `foldedRouteUnderContinuation`，这一类问题本身还在。

这次要在公开推广之前定下数据模型：一个对话可以由多个独立文件组成，每个文件各自折叠，并能恢复到自己的路径。这类决定越早定越便宜，等到有公开用户再改，就得替用户迁移数据。

## 做的范围

1. **文件位置只认挂载自己的命名空间。**
   - 删除 `canonicalSessionRoutes` 中按 Codex 元数据选路的逻辑（`internal/cli/fs_service.go`），删除 `internal/cli/fs.go` 主循环中的 `MoveSessionAt`。
   - 文件经过挂载改名时，由 `renameManagedLocked` 持久化新路径，Codex 和本项目自己的 archive 都走这条路。
2. **旧库回填。**
   - 已有约 1,600 个对象保留原有的 `<uuid>` 键和 pack，只补齐 `Names` 中的路径记录。
   - 顺序很重要：必须先跑完中断迁移的恢复，再回填 `Names`。原因是 `internal/cli/fs.go` 约 2760 行处一旦看到 `Names[id]`，就会跳过恢复。
   - 回填时不能直接相信 `mounted.json`，事故机器上它可能记着错误的续写路径。要逐个核对 manifest 中的原路径、`NativeSnapshot`，以及目标路径上是否已有原生文件。证据互相冲突时保留两份数据，报告具体路径，不自动覆盖。
3. **新文件按文件纳管。**
   - 所有新纳管的文件都分配随机 `file-<128bit>` 键，复用 `managed_namespace.go` 中已有的机制。适用范围包括原件、续写、分叉、子代理，以及删除后同名重建的文件。
   - `thread_id` 和 `rollout_id` 只作为诊断信息，不参与路由和存储寻址。
   - 候选文件通过扫描 `sessions/` 和 `archived_sessions/` 得到，不再读数据库。
   - 扫描必须排除：已在 `Names` 中的、`Pending` 状态的、`Cleanup` 待清理项、xattr carrier 空壳、fallback 文件、私有留存副本、正在替换的文件。
   - 候选文件至少要连续两轮观测都没有变化。
4. **纳管事务复用现有模型。**
   - 流程沿用已验证的无 SQLite 事务：`Pending` → 打包 → 在锁内复核 `SameFile`、size、mtime 和无活跃 writer → 发布 `Path` 和 `Cleanup`。
   - 不为子进程 `fs migrate <id>` 另外设计一套崩溃恢复协议。
5. **还原和清理不再依赖 SQLite。**
   - 还原成原生文件的校验，改为绑定 `(fileID, generation, Names[id].Path, SHA256, 目标路径空闲)`，并保留写锁检查。
   - 文件被 unlink 后（包括 Codex 压缩成 `.zst` 后删掉 `.jsonl`），要确认在没有 SQLite 的情况下，tombstone 和 GC 也能闭环，重启后文件不会重新出现。
   - 主循环中 `exists && route == ""` 的分支会直接 `continue`，跳过 `syncCanonicalRetirement`，需要复查这条路径。
   - 两棵内置目录下的删除、卸载、还原，本期必须闭环。
6. **接受 `<session-id>` 的 CLI 命令**，需要支持通过路径（`--path`）或 `Names` 反查来定位文件。

## 不做的范围

| 事项 | 理由 |
|---|---|
| 可配置 profile，以及替换约 40 处 `/sessions/`、`/archived_sessions/` 前缀 | Carbon 和 Claude 的结论是不做，Astra 也认为可以暂缓。改用不透明文件键后，就不需要从文件名提取 ID；在发版前大改约 40 处安全校验，只会扩大回归面。Codex 的扫描常量只保留在 `internal/enroll` 内部。 |
| 任意根目录、通用删除协议、Claude 适配 | 等真正接入第二个 agent 时再做。 |
| Codex 专用功能 | 路由保护（`internal/sessionns/routing_guard.go`）、原生 `.zst` 接管、离线工具（archive、remove-contained、fork-family、contains）保持原样。 |

## 实施顺序

1. 止血：先跑崩溃恢复，再回填 `Names` 并做冲突检测；然后摘除 SQLite 选路和 `MoveSessionAt`。
2. `file-<128bit>` 目录扫描，以及 `Pending -> Path` 的原子纳管。
3. 不依赖 SQLite 的还原、unlink 后的 GC、卸载。
4. 测试，内容见下一节。

## 验收

1. **旧库升级演练。**
   - 用真实旧库的副本，并注入事故状态的错误 `mounted.json` 和中断迁移的夹具。
   - 验证顺序确实是先恢复、后回填。
   - 验证没有任何原生续写文件被遮蔽。
2. **断库盲跑。** 移走或锁住 `state_5.sqlite` 后，验证以下全链路正常：冷启动挂载、读写和追加、新文件纳管、归档改名、unlink 后的 GC、还原成原生文件。
3. **真实 app-server 端到端测试。**
   - 环境：隔离的 `CODEX_HOME`、真实 FSKit、目标版本的 Codex。
   - 在已折叠的线程上保持 writer 打开，依次运行：resume、compact、edit、revert、fork、归档往返、delete。
   - 等 `<thread>_<new>.jsonl` 空闲并被纳管后，再续写出 `_new2`。
   - 断言：没有 EIO；每个文件都逐字节正确；分页历史能回读到原件；追加只写进预期的文件。
4. **边界情况。**
   - `.bak` 替换后仍持有旧 FD；
   - `.zst` 压缩后重启，`.jsonl` 不会重新出现；
   - 处于 `Pending` 时崩溃，能正确恢复；
   - 卸载后能干净地还原成原生文件；
   - daemon 重启和在线升级。
5. **灰度顺序。**
   1. 用户真机 `~/.codex` 稳定运行；
   2. 发放 macOS 隔离测试包；
   3. Linux FUSE3、Windows WinFsp 各自在真机通过后，才宣传对应平台的支持。

## 风险

- 旧库里有发生过路由错位的记录，回填时要能识别并处理。
- 扫描器可能误碰 `nativeRoot` 下的 carrier 空壳，或正在写入的文件。
