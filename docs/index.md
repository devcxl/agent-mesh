---
layout: home

hero:
  name: Agent-Mesh
  text: 把多台电脑上的 AI 编程助手，连成一个团队
  tagline: 一个“调度中心”负责派活，几台电脑负责干活，桌面端和手机负责看进度、批准危险操作。数据放在你自己的服务器上。
  image:
    src: /agent-mesh/logo.svg
    alt: Agent-Mesh
  actions:
    - theme: brand
      text: 5 分钟看懂
      link: /guide/what-is-agent-mesh
    - theme: alt
      text: 自部署
      link: /ops/self-hosting

features:
  - icon: 🖥️
    title: 多设备协作
    details: 笔记本算力不够，就把任务交给台式机或 GPU 主机；会话、代码和进度始终跟着任务走，不用手动搬文件。
  - icon: 🔐
    title: 安全审批
    details: 删除文件、执行脚本这类危险动作会先暂停，等你在桌面端或手机上签字同意后才继续，避免 AI “手滑”。
  - icon: 💾
    title: 断点续跑
    details: 每次对话和代码都有“游戏存档”；网络断了能续传，对话可回到之前的检查点（beta.10 默认仅恢复对话历史、不修改本地文件与 Git 工作树，破坏性工作树恢复暂未开放）。
  - icon: 📴
    title: 离线可看
    details: 桌面端保留只读缓存，短时断网仍能翻看最近的看板与会话；恢复连接后自动对齐最新状态（只读，不允许离线改数据）。
  - icon: 🏠
    title: 自部署
    details: Hub、执行节点和桌面端都可以装在自己的服务器或电脑上。模型密钥只留在 Hub，不散落到每台设备。
  - icon: 🔎
    title: 可观测
    details: 提供 OpenTelemetry、结构化日志与 Prometheus 告警骨架，方便看清任务卡在哪、哪台设备掉线了。
---

## 这是什么？

Agent-Mesh 是一个**多设备协同的 AI 编程工作台**。你可以把它想成一家小小的“外包公司”：

- **Hub（调度中心）** 记录所有任务、账号和审批，是唯一的“账本”；
- **节点（node）** 是真正干活的电脑，AI 在沙箱里改代码、跑命令；
- **桌面端 / 手机** 是看板和遥控器，用来看进度、批危险操作。

> **一句话总结**：让 AI 编程不再困在一台电脑、一个终端窗口里，而是能安全地跨设备分工、远程审批、随时回档。

## 现在是什么状态？

项目处于 **v0.0.1-beta** 早期阶段（当前 beta.17）：核心后端、CLI、Web/PWA 与桌面端已经可用，管理控制台与 `agent-cli` 已支持智能体与工作区作用域模型目录管理（全局智能体/全局目录保持系统管理员只读）；桌面端默认以 `daemon` 模式托管并在启动时自动发现 `node.json` / `/etc/agent-node/node.json` 与引导初始化；节点入网主路径是独立 `agent-node` 的 `agent-node setup --hub <URL>`；beta.15 集中加固了审批/目录/LLM 网关/心跳 fencing/SSE 设备来源 IP/节点执行链路与 task-less 子会话派发（schema v27），beta.16 进一步让工作树根内非危险命令默认免审批（危险命令仍强制审批），beta.17 修复 Web/PWA 交互与移动端管理入口、改善审批/会话/文件/设置体验并恢复智能体内置工具选择器；破坏性工作树恢复默认停用（仅 `agentmesh_restore_dev` 开发/CI 能力，跟踪 #84）。开始之前请先读[第一次运行](/guide/first-run)里的“已知限制”，避免踩坑。

## 从哪里开始？

| 你是…… | 建议 |
|---|---|
| 第一次听说这个项目 | [Agent-Mesh 是什么](/guide/what-is-agent-mesh) → [核心概念速查](/guide/core-concepts) |
| 想在自己电脑上跑起来 | [第一次运行](/guide/first-run)（`agent-node setup` 一键入网） → [自托管部署指南](/ops/self-hosting) |
| 想看架构和数据库设计 | [系统架构总览](/architecture/overview) → [数据库设计](/database/schema) |
| 负责部署和值班 | [自托管部署指南](/ops/self-hosting) → [灾难恢复运行手册](/ops/dr-runbook) |
