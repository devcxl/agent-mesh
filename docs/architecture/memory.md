# 长期记忆提炼（Memory Extraction）

> **一句话总结**：长期记忆是 AI 的“备忘录”，会话结束后把值得记住的事实、偏好和流程存起来，下次能查。
>
> **读完你会知道**：
> 1. 记忆怎么从会话里提炼出来；
> 2. `deterministic` 和 `llm` 两种提取器有什么区别；
> 3. 怎么防止密钥泄露、怎么限制费用和乱写。
>
> **适合谁**：配置记忆模型、关心隐私与费用的同学。先看[核心概念](../guide/core-concepts.md)，查词用[术语表](../guide/glossary.md)。

## 0. 先打个比方

像下班前整理工作笔记：只把明天还用得上的抄进小本子（`memories`），敏感信息先涂掉；小本子按工作空间分开，放在带锁抽屉里。

抄笔记有两种方式：自己按固定格式抄（`deterministic`），或让助理读完聊天记录帮你总结（`llm`）。助理不靠谱（超时、答非所问）时，就退回自己抄，保证笔记不会断档。

## 1. 目标与边界

- **目标**：会话结束后把稳定事实、偏好、决策与可复用流程提炼为 `memories` 行，供 `memory_search` 混合检索；
- **队列**：`memory_extraction_runs` 持久化队列 + `claim_token`（领取凭证）+ 租约 + `dead_letter`（死信队列：多次失败后隔离起来，避免堵住正常任务），实现细节见 `internal/hub/memory` 与[数据库契约](../database/schema.md)；
- **不阻塞会话**：worker 在后台消费队列，单次 run 失败只影响该批次；
- **不暴露密钥**：提取器只看到 Hub 已脱敏的会话块；模型供应商密钥只在 Hub 内解密，绝不发往节点或日志。

## 2. 两种提取器

| 模式 | 触发 | 特点 | 适用 |
|---|---|---|---|
| `deterministic`（默认） | 无需配置 | 识别 `remember:` / `preference:` / `fact:` 显式标记；零外网、零费用 | 单机、隐私敏感、未配置模型目录 |
| `llm` | 显式开启 | 从模型目录解析模型与 provider，经 Vault（本项目保存密钥的加密仓库）解密 API Key，调用共享 `internal/llm/chat` 适配层 | 需要从自然对话中抽取隐含事实 |

`deterministic` 是“按固定规则抄笔记”，只认显式标记；`llm` 是“让模型读懂对话再总结”，更灵活但会产生调用费用。

`llm` 模式下仍保留 `deterministic` 作为**运行期 fallback**：供应商错误、超时、JSON 无效、密钥失效等都会降级到确定性提取，队列批次不会丢失。

> **常见误解**：开启 `llm` 并不等于“所有记忆都由模型生成”。模型一出问题，系统就自动退回 `deterministic`；它保证的是“不会因为模型故障丢掉这批记忆”。

## 3. 配置

```bash
# deterministic（默认，等价于不设置）
AGENT_MESH_MEMORY_EXTRACTOR=deterministic

# llm：至少提供 model_id 或 model_code 之一
AGENT_MESH_MEMORY_EXTRACTOR=llm
AGENT_MESH_MEMORY_MODEL_CODE=deepseek-v4.1-flash
# 可选：按 id 精确指定（优先于 model_code）
# AGENT_MESH_MEMORY_MODEL_ID=0190f2a1-1111-7222-8333-444455556666
# 可选：provider id 或 name；同名 model_code 存在于多个 provider 时必须指定
# AGENT_MESH_MEMORY_PROVIDER=opencode
```

模型与 provider 来自 `models` / `model_providers`：

- `models.is_enabled = true` 且 `model_providers.is_enabled = true`；
- `model_providers.base_url` 为空时沿用 `chat.Provider` 的供应商默认值（如 Ollama 本地地址）；
- `model_providers.secret_id` 指向 Vault `secrets` 行，Hub 通过 `vault.Service.DecryptSecretSystem` 在 system 事务内解密；
- `model_providers.extra_headers` 中字符串值会原样附加到出站请求头。

启动时若 `llm` 配置无法解析（模型缺失、provider 禁用、密钥无法解密等），Hub **不会启动失败**，而是记录 warning 并回退到 `deterministic`。运行期供应商失败同样回退，并记录脱敏后的原因。

### 3.1 向量嵌入（可选）

```bash
# 至少提供 model_id 或 model_code 之一；provider 可选
AGENT_MESH_MEMORY_EMBEDDING_MODEL_CODE=text-embedding-3-small
# AGENT_MESH_MEMORY_EMBEDDING_MODEL_ID=0190f2a1-1111-7222-8333-444455556666
# AGENT_MESH_MEMORY_EMBEDDING_PROVIDER=opencode
```

嵌入与提取共用同一套模型目录 + Vault 解析逻辑，通过 OpenAI 兼容的 `POST /embeddings` 调用；绑定在首次使用时惰性解析并短 TTL 缓存。启动时只校验显式配置（ID 是否为 UUID、provider 是否缺少 model 选择），**不会**探测供应商，因此供应商短暂不可用不会阻塞启动。

- **提取**：worker 为候选生成向量；供应商失败、超时、返回数量/维度不符时只记录状态并继续落库，绝不因嵌入失败而回滚整次提取；
- **检索**：`AdminService.SearchMemories` 和内置 `memory_search` 在调用方未提供向量时，用同一 embedder 在服务端嵌入查询文本，再走混合检索；嵌入失败/超时/未配置时自动降级为纯文本，并在响应中返回 `search_mode=TEXT` 与脱敏的 `degraded_reason`；
- **状态**：`memories.embedding_status` 取值为 `pending / ready / failed / skipped / stale`，`embedding_error_redacted` 保存截断后的脱敏原因，`embedding_attempted_at` 记录最后一次尝试时间；
- **回填**：`AdminService.ReembedMemories({workspace_id, limit})` 按 workspace 分批（≤100，单批内每 16 条一次请求）重嵌入缺失、`failed/stale` 或绑定旧模型代码的有效记忆，幂等、租户隔离，已失效/被取代的行不会被处理；
- **费用**：本阶段不记账嵌入调用费用，`memory_extraction_runs.cost_usd` 只覆盖提取模型；
- **真实调用**：需要供应商真实 API Key。CI 与单元/集成测试使用 `httptest`/fake embedder，不访问外部供应商。

## 4. 结构化输出契约

系统提示要求模型只返回 JSON（一种结构化文本格式），版本为 `memory_candidates.v1`：

```json
{
  "memories": [
    {
      "memory_type": "fact|preference|episodic|procedural",
      "content": "string (1..8192)",
      "importance": 1,
      "confidence": 0.9,
      "trust_level": "verified|agent_inferred|unverified",
      "source_message_id": "optional uuid"
    }
  ]
}
```

Hub 侧校验：

- JSON 必须是单一对象，`memories` 为数组，未知字段直接拒绝；
- `memory_type` 必须属于 `fact/preference/episodic/procedural`；
- `importance ∈ [1,10]`，`confidence ∈ [0,1]`，超界/缺省时回落到安全默认值；
- **trust clamp（信任级别封顶）**：模型永远不能把记忆标为 `verified`（已验证）；即使返回 `verified` 也会降为 `agent_inferred`（模型推断），只有用户消息来源的确定性提取才可能保持 `verified`；
- `source_message_id` 必须是 UUID；worker 还会根据输入块角色再次校验 provenance（这条记忆到底来自哪条消息）。

任一候选不满足 schema 时整次模型输出被视为无效 → 触发确定性 fallback。

## 5. 脱敏与隐私

- worker 在调用任何 extractor 前对会话块执行 `protocol.Redactor`（脱敏器，把 API Key、Token、私钥等替换掉）；
- `LLMExtractor` 在拼装 prompt 前再次脱敏，形成双层防线；
- 模型返回的候选内容与 metadata 在落 PostgreSQL 前再次脱敏；
- fallback 日志只记录错误原因（同样脱敏并截断），不记录 prompt、候选内容或密钥；
- Vault 明文密钥仅存在于 `ModelBinding` 内存结构，`String()`/`GoString()` 均输出 `[REDACTED]`。

## 6. 资源与费用边界

| 限制 | 默认 | 硬上限 |
|---|---|---|
| 单次输入 prompt | 24,000 runes（Unicode 字符数） | 由 `LLMExtractor.MaxInputRunes` 控制 |
| 输出 token | 模型 `max_output_tokens` | 4,096 |
| 候选数量 | 10 | 20 |
| 单次调用超时 | 20s | 60s |
| 单次响应体 | — | 256 KiB |

费用按 `models.pricing_per_1m`（`input_usd` / `output_usd` / `cache_read_usd` / `cache_write_usd`）与供应商返回的 token usage 以定点数计算：
- `memory_extraction_runs.token_usage` 记录输入/输出/缓存 token；
- `memory_extraction_runs.cost_usd` 记录本次 run 费用（`NUMERIC(18,6)`）；
- `memory_extraction_runs.model_id` 记录实际使用的模型。

未配置价格时费用为 `0.000000`；费用是供应商 usage 的估算值，最终账单以供应商为准。

## 7. 已知限制

- 不支持 `model_providers.device_endpoint_id` 的设备端点解析：记忆提取只使用 `base_url` 或供应商默认地址；
- 单次 run 内不做重试：失败由队列退避与 `max_attempts` 负责；
- 模型输出严格按 schema 校验，带解释性前后缀的响应会回退到确定性提取；
- 嵌入回填当前由显式 `ReembedMemories` RPC 触发，尚未内置后台周期 worker；
- 嵌入调用没有独立费用记账；真实供应商调用需要真实 Key，测试只使用 fake/httptest。
