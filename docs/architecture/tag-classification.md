# 标签自动分类（Tag Classification）

## 1. 目标与边界

- **输入**：任务标题、描述、看板列、已有标签词表（`task_tags.name` + `description`）；
- **输出**：带置信度的多标签建议（`TagSuggestion`）；
- **不生成文本**：分类后端只回答结构化决策问题，不产生自由文本；
- **不自动建标签**：分类器只能使用已有标签；新标签建议必须人工确认（`allow_new_tag_suggestions`）；
- **可插拔**：TypeSafe System One、OpenCode Console、Gemini、OpenCode Chat 统一到同一接口。

## 2. 可用后端（2026-12 现状）

| 后端 | 端点 | 认证 | 模型示例 | 特点 |
|---|---|---|---|---|
| TypeSafe 官方 | `https://api.typesafe.ai/v1/systemone` | `Authorization: Bearer <TypeSafe API Key>` | `jev-latest` | 原生 `noul` / `choice` / `score`，无流式 |
| **OpenCode Console（推荐默认）** | `https://opencode.ai/inference/systemone/v1/systemone` | `Authorization: Bearer <OpenCode Console API Key>` | `jev-1.13-free`（限时免费）、`jev-1.13`（$0.042/1M 输入）、`jev-1.14`、`gemini-decision-1`（$0.10/1M）、`gpt-6-luna-decision` | 与 TypeSafe 协议一致；同一端点托管多种决策模型 |
| Gemini API | `generativelanguage.googleapis.com` | `x-goog-api-key` / OAuth | `gemini-*` | 原生结构化输出（`responseSchema`） |
| OpenCode Chat | `https://opencode.ai/inference/openai/v1/chat/completions` | Bearer Console Key | `deepseek-v4.1-flash` 等 | OpenAI 兼容；JSON Schema 结构化输出 |

注意事项：

- `jev-1.13-free` 是**限时免费**模型，运行 Jev 1.13；免费层级对话模型仅限 OpenCode 客户端使用，System One 免费模型的第三方可用性以 OpenCode 控制台条款为准，生产环境必须配置付费 fallback。
- OpenCode Console 的可用模型与价格以 `https://opencode.ai/inference/v1/models` 和官方文档为准；本表只固化默认值。
- 决策模型不返回文本与推理过程，只返回类型化答案；不要把 `noul` 概率当作正确率。

## 3. 配置模型

### 3.1 Provider 与 Model

`classifier_kind = 'typesafe_systemone'` 同时覆盖 TypeSafe 官方与 OpenCode Console（二者 wire-compatible）；`provider_type` 区分端点与凭证：

```sql
-- OpenCode Console System One（默认分类后端）
INSERT INTO model_providers (id, name, provider_type, base_url, secret_id, is_enabled)
VALUES (
  '...provider-id...',
  'opencode-systemone',
  'opencode',
  'https://opencode.ai/inference/systemone/v1/systemone',
  '...secret-id...',  -- secrets.secret_type = 'api_key'，值为 OpenCode Console Key
  true
);

-- 免费开发模型
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities)
VALUES (
  '...model-id-free...',
  '...provider-id...',
  'jev-1.13-free',
  'Jev 1.13 Free',
  8192,     -- 以 /v1/models 元数据为准，此处为保守占位
  64,
  '{"decision": true, "primitives": ["noul","choice","score"]}'
);

-- 生产付费备选
INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities)
VALUES
  ('...model-id-jev13...', '...provider-id...', 'jev-1.13', 'Jev 1.13', 8192, 64,
   '{"decision": true, "primitives": ["noul","choice","score"]}'),
  ('...model-id-gemini-decision...', '...provider-id...', 'gemini-decision-1', 'Gemini Decision 1', 8192, 64,
   '{"decision": true, "primitives": ["noul","choice","score"]}');
```

### 3.2 分类策略

```sql
INSERT INTO tag_classification_policies (
  workspace_id, is_enabled, classifier_kind, strategy, model_id,
  trigger_events, min_confidence, max_tags, auto_apply, allow_new_tag_suggestions, metadata
) VALUES (
  '...workspace-id...', true,
  'typesafe_systemone', 'per_tag_noul',
  '...model-id-free...',
  '{task.created, task.updated}',
  0.600, 5, false, false,
  '{"fallback_model_ids": ["...model-id-jev13...", "...model-id-gemini-decision..."],
    "max_questions_per_request": 64,
    "timeout_seconds": 8}'
);
```

- `auto_apply = false`（推荐初始值）：结果只作为建议，桌面端人工确认后再写 `task_tag_links`；
- 稳定后可对高置信度标签开启 `auto_apply`，但必须保留低置信度人工复核；
- fallback 链放在 `metadata.fallback_model_ids`，按顺序尝试；**不跨 `classifier_kind`**（决策模型 → 决策模型，结构化 LLM → 结构化 LLM）。

## 4. 请求映射

### 4.1 多标签：每标签一个 `noul`

`state` 只放任务标题 + 描述 + 当前看板列；`questions` 的 key 使用稳定的 `tag_<tag_id>`：

```bash
curl https://opencode.ai/inference/systemone/v1/systemone \
  -H "Authorization: Bearer $OPENCODE_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "jev-1.13-free",
    "state": "标题：实现 OAuth 登录\n描述：为 Web 端增加 Google OAuth 回调，涉及数据库迁移与会话表。",
    "questions": {
      "tag_backend": {
        "type": "noul",
        "instructions": "该任务是否属于「backend」标签？服务端 API 与数据库相关。"
      },
      "tag_frontend": {
        "type": "noul",
        "instructions": "该任务是否属于「frontend」标签？前端 UI 与交互相关。"
      },
      "tag_security": {
        "type": "noul",
        "instructions": "该任务是否属于「security」标签？认证、授权与安全相关。"
      }
    }
  }'
```

响应映射：

```json
{
  "model": "jev-1.13",
  "answers": {
    "tag_backend":  { "type": "noul", "noul": 0.91 },
    "tag_frontend": { "type": "noul", "noul": 0.35 },
    "tag_security": { "type": "noul", "noul": 0.78 }
  },
  "usage": { "input_tokens": 120, "output_tokens": 12 }
}
```

规则：

- `noul >= min_confidence` 的标签进入候选，按概率降序取前 `max_tags`；
- 问题描述必须包含标签名与 `task_tags.description`，否则分类质量不可控；
- 标签较多时按 `max_questions_per_request` 分批请求（默认 64，基于 TypeSafe 对多问题低开销的特性）。

### 4.2 单标签：一个 `choice`

```json
{
  "model": "jev-1.13-free",
  "state": "任务标题 + 描述",
  "questions": {
    "primary_tag": {
      "type": "choice",
      "instructions": "选择最匹配的一个标签。",
      "criteria": {
        "backend": "服务端 API 与数据库相关",
        "frontend": "前端 UI 与交互相关",
        "security": "认证、授权与安全相关"
      }
    }
  }
}
```

响应中的 `choice` 为标签名（工作空间内唯一），`confidence` 与 `probabilities` 用于阈值与 UI 展示；`task_tag_links` 记录 `reason`。

### 4.3 LLM 结构化：`json_multi_label`

要求严格 JSON Schema（Gemini `responseSchema` / OpenCode Chat 的 `response_format`）：

```json
{
  "type": "array",
  "items": {
    "type": "object",
    "properties": {
      "tag_name": { "type": "string" },
      "confidence": { "type": "number", "minimum": 0, "maximum": 1 },
      "reason": { "type": "string", "maxLength": 200 }
    },
    "required": ["tag_name", "confidence"]
  }
}
```

落库前必须做 schema 校验并解析 `tag_name → task_tags.id`；未知标签按 `allow_new_tag_suggestions` 处理（只生成草稿）。

## 5. 执行管线

1. **事件入队**：`task.created` / `task.updated` 触发 `tag_classification_runs(status='queued')`；`input_hash = sha256(标题 + 描述 + 标签词表版本)` 去重；
2. **领取**：worker 用 `FOR UPDATE SKIP LOCKED` 批量领取，避免多实例重复；
3. **组装 state**：标题 + 描述 + 看板列 + 已有标签；**先做敏感信息脱敏**（API Key、Token、私钥正则）；
4. **调用分类器**：超时（默认 8s）+ 有界重试（最多 3 次，指数退避 + 抖动）+ 熔断；
5. **校验**：类型化 `TagSuggestion` 校验；失败重试后标记 `failed`，绝不写入未校验结果；
6. **阈值与落库**：`min_confidence` / `max_tags` / `auto_apply`；写入 `task_tag_links(source='classifier', confidence, classifier_run_id, reason)` 与 `task_events(classification_applied)`；
7. **审计**：`suggestions`、`applied_tag_ids`、`model_id`、`token_usage`、`latency_ms` 全量落 `tag_classification_runs`。

## 6. Fallback、限流与成本

- **Fallback**：`metadata.fallback_model_ids` 顺序尝试；仅在同一 `classifier_kind` 内回退；
- **限流**：按工作空间配置 `requests_per_minute` 与月度预算；429 按 `Retry-After` 退避；
- **熔断**：连续失败（如 5 次）暂停该策略 5 分钟，避免雪崩与费用失控；
- **成本**：Jev 1.13 输入约 $0.042/1M tokens、输出免费；`gemini-decision-1` 约 $0.10/1M；分类调用计入 `token_usage` 与工作空间预算；
- **免费模型**：`jev-1.13-free` 仅用于开发/低量验证，生产默认付费模型并配置回退。

## 7. 安全与隐私

- 发送给第三方分类器的内容仅限任务标题/描述与标签词表，**不发送**代码、凭证、附件、会话全文；
- 调用前做密钥模式脱敏；工作空间可关闭外部分类（`is_enabled=false`），改用本地规则或纯人工标签；
- 优先选择零留存供应商；免费模型的隐私条款可能不同（如部分免费模型会收集反馈数据），需在 UI 明示；
- 分类结果与原始输入保留审计，但按工作空间的数据保留策略定期清理 `tag_classification_runs.suggestions`。

## 8. 评测与调优

- 用人工标注样本评估各后端的一致率；**置信度是校准信号，不是正确率保证**；
- 阈值按标签分别调优（不同标签的语义边界差异很大）；
- 桌面端保留"待确认建议"入口，低置信度结果必须人工复核；
- 标签 `description` 是分类质量的核心资产，词表变更应触发 `input_hash` 版本更新与重新分类。
