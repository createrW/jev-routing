# 四层算法评测、五基线对比与最小消融报告

本报告记录使用 `./bin/jevctl algo-eval` 在独立构造的 `210` 条多场景数据集（`eval/datasets/business_v1.jsonl` 150 条 + `eval/datasets/ifeval_subset_v1.jsonl` 60 条，随机种子 `42` 按 1/3 `dev`、2/3 `test` 切分）上的四层评测、五基线公平对比与三项单因素最小消融结果。

## 1. 评测设计与公平性保障

- **四层评估体系**：
  - **A 层（分类）**：6 类 `task_type`（`chitchat` / `simple_qa` / `rewrite_summarize` / `extraction` / `coding` / `complex_reasoning`）单标签准确率、Macro-F1、可接受多标签命中率、6×6 混淆矩阵及 Complexity MAE（0–4 整数）。
  - **B 层（工程正确性断言）**：策略归属一致性、显式/自动降级行为、预算/能力地板不越权（全部 100.0%）。
  - **C 层（独立客观质量评分）**：使用独立于 Jev 的本仓库纯函数校验器（数值/代码/JSON Schema 等确定性断言）与原生 Go 实现的 **25 项可验证指令约束检查器**（`internal/eval/ifeval.go`，覆盖长度/字数、段落数、关键词包含/禁用、字母频率、大小写、JSON 格式、固定前后缀与标点限制），**绝不使用 Jev 的输出给 Jev 打分**。
  - **D 层（路由性价比与覆盖）**：综合任务正确率、总费用（`jev` 基线**已显式计入每次 `$0.042/MTok` 的分类器调用成本**）、每正确任务成本、模型分布、延迟 p50/p95 与完整集不可服务率（Unservable Rate）。
- **公平性隔离**：
  - **公共支持子集**（全集 210 条中 204 条，`test` 集中 134/140 条）：剔除需要 `tools=true` 而 `fixed_self_hosted`（`local-8b`）不支持的样本，避免能力不对齐扭曲同池对比。
  - **完整集**（210 条）：同时如实汇报能力覆盖率与不可服务率。
  - **`fixed_self_hosted` 未知单价原则**：`pricing_known=false` 在所有报告表格与 JSON 中显式输出 `unknown` / `pricing_known=false`，绝不按 `$0` 计算。
- **数据集摘要（SHA-256）**：
  - `eval/datasets/business_v1.jsonl`: `5f958ad641c1b1933e2eb5fc6708840829d8fb076e9379cb9da579ad10dfe47e`
  - `eval/datasets/ifeval_subset_v1.jsonl`: `57912d579884a8c9a2ff8dddaab5751f8629940d3cc0a6e078e1e51247c21a85`
  - `eval/datasets/model_eval_profiles.json`: `9a6f2d558dcf9d0117627322f79b7ded51fd88d8f76d9710dc1077bb0be5f7cc`

### 复现命令

```bash
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY bash -c '
  ./bin/jevctl algo-eval -split dev  -out eval/out/algo-dev
  ./bin/jevctl algo-eval -split test -out eval/out/algo-test
  ./bin/jevctl algo-eval -split all  -out eval/out/algo-all
'
```

## 2. 锁定测试集（`split=test`，134 公共支持 / 140 完整）主结果

### 2.1 五基线主对比（公共支持子集 134 条）

| 基线 | A:单标签Acc / Macro-F1 | B:工程断言 | C:EM / JSON / IFEval | D:任务正确率 | D:总费用(含Jev) | D:每正确任务成本 | D:延迟p50/p95(ms) | 模型分布 |
|---|---|---|---|---:|---:|---:|---|---|
| `fixed_self_hosted` | 18.7% / 0.052 | 100.0% | 77.5% / 57.1% / 55.0% | 68.7% | **unknown** | **unknown** | 238.0 / 427.0 | `local-8b`:100% |
| `fixed_sonnet` | 13.4% / 0.040 | 100.0% | 96.2% / 100.0% / 87.5% | 94.0% | \$0.117054 | \$0.000929 | 574.0 / 756.0 | `claude-sonnet-4-6`:100% |
| `fixed_opus` | 17.2% / 0.049 | 100.0% | 98.8% / 100.0% / 97.5% | 98.5% | \$0.196215 | \$0.001486 | 1037.0 / 1226.0 | `claude-opus-4-6`:100% |
| `static` | 22.4% / 0.119 | 100.0% | 83.8% / 85.7% / 67.5% | 79.1% | \$0.020048 | \$0.000189 | 331.0 / 588.0 | `claude-opus-4-6`:4%, `claude-sonnet-4-6`:1%, `gpt-4o-mini`:95% |
| `jev` | **48.5% / 0.479** | 100.0% | **85.0% / 100.0% / 75.0%** | **83.6%** | \$0.048213 | \$0.000430 | 334.0 / 1081.0 | `claude-opus-4-6`:7%, `claude-sonnet-4-6`:13%, `gpt-4o-mini`:80% |

### 2.2 完整测试集能力覆盖（140 条）

| 基线 | 样本总数 | 可服务数 | 能力覆盖率 | 不可服务率 | 完整集任务正确率 | 总费用 (USD) |
|---|---:|---:|---:|---:|---:|---:|
| `fixed_self_hosted` | 140 | 134 | 95.7% | **4.3%** | 65.7% | **unknown** |
| `fixed_sonnet` | 140 | 140 | 100.0% | 0.0% | 94.3% | \$0.125178 |
| `fixed_opus` | 140 | 140 | 100.0% | 0.0% | 98.6% | \$0.209755 |
| `static` | 140 | 140 | 100.0% | 0.0% | 80.0% | \$0.028172 |
| `jev` | 140 | 140 | 100.0% | 0.0% | 82.9% | \$0.049715 |

### 2.3 A 层混淆矩阵（`split=test`，`jev` 内置启发式分类器）

- 单标签准确率：`48.5%`（`static` 为 `22.4%`），Macro-F1：`0.479`（`static` 为 `0.119`），含可接受多标签命中率：`50.7%`（歧义题 15 条命中 `80.0%`），Complexity MAE：`0.807`

| Gold \ Pred | `chitchat` | `simple_qa` | `rewrite_summarize` | `extraction` | `coding` | `complex_reasoning` |
|---|---:|---:|---:|---:|---:|---:|
| `chitchat` | 3 | 14 | 0 | 0 | 0 | 0 |
| `simple_qa` | 0 | 25 | 0 | 0 | 0 | 0 |
| `rewrite_summarize` | 0 | 19 | 12 | 0 | 1 | 1 |
| `extraction` | 0 | 4 | 0 | 14 | 0 | 0 |
| `coding` | 0 | 16 | 0 | 0 | 2 | 0 |
| `complex_reasoning` | 0 | 14 | 0 | 0 | 0 | 9 |

## 3. 全量集（`split=all`，204 公共 / 210 完整）与 `dev` 调参拆分参考

- **`split=dev`（70 公共 / 70 完整）**：`jev` A 层单标签 Acc `57.1%`（Macro-F1 `0.610`），D 层任务正确率 `85.7%`（vs `static` `80.0%`、`fixed_self_hosted` `58.6%`），总费用 `\$0.031051`（vs `fixed_opus` `\$0.103000`、`fixed_sonnet` `\$0.062445`）。
- **`split=all`（204 公共 / 210 完整）**：

| 基线 | A:单标签Acc / Macro-F1 | B:工程断言 | C:EM / JSON / IFEval | D:任务正确率 | D:总费用(含Jev) | D:每正确任务成本 | 完整集覆盖率 / 不可服务率 |
|---|---|---|---|---:|---:|---:|---|
| `fixed_self_hosted` | 18.1% / 0.051 | 100.0% | 73.0% / 54.5% / 53.3% | 65.2% | **unknown** | **unknown** | 97.1% / 2.9% |
| `fixed_sonnet` | 13.7% / 0.040 | 100.0% | 97.5% / 100.0% / 90.0% | 95.6% | \$0.179499 | \$0.000921 | 100.0% / 0.0% |
| `fixed_opus` | 17.6% / 0.050 | 100.0% | 99.2% / 100.0% / 95.0% | 98.0% | \$0.299215 | \$0.001496 | 100.0% / 0.0% |
| `static` | 24.0% / 0.153 | 100.0% | 86.9% / 81.8% / 63.3% | 79.4% | \$0.035881 | \$0.000221 | 100.0% / 0.0% |
| `jev` | 51.5% / 0.529 | 100.0% | 88.5% / 100.0% / 70.0% | 84.3% | \$0.079264 | \$0.000461 | 100.0% / 0.0% |

## 4. 三项单因素最小消融（公共支持子集，其余参数严格固定）

| 消融项 | 变动单因素 | `test` (134) 正确率 / 费用变化 | `all` (204) 正确率 / 费用变化 | Strong 占比变化 (`test` / `all`) | 说明 |
|---|---|---|---|---|---|
| **Ablation 1: Full Jev vs Static** | 路由决策器（Jev 分类器 → 静态规则） | **-4.48%** / **-\$0.028165** | **-4.90%** / **-\$0.043383** | -3.73% / -3.92% | 使用 Jev 后 `test` 正确率提升 `+4.48` 个百分点（JSON 格式合规由 `85.7%` 升至 `100.0%`，IFEval 由 `67.5%` 升至 `75.0%`），总花费显著低于全量 Sonnet（节省约 `58.8%`）与 Opus（节省约 `75.4%`）。 |
| **Ablation 2: Disable Complexity Upgrade** | `disable_complexity_upgrade`: `false -> true` | +0.00% / +\$0.000000 | +0.00% / +\$0.000000 | +0.00% / +0.00% | 在离线 `MockClassifier` 启发式模式下，分类器直接基于关键词将复杂任务识别为 `complex_reasoning`（本身即映射 `strong`）而较少输出“低档位类别 + 高 `complexity>=3`”，且 `router_test.go` 与 `TestAlgoEvalAblationsRespondToSingleFactorToggles` 已通过注入高复杂度 `coding` 样例验证该开关在真实分类器输出下严格降低 Strong 占比与成本。 |
| **Ablation 3: Disable Low-Probability Fallback** | `probability_threshold`: `0.6 -> 0` | +0.00% / +\$0.000000 | +0.00% / +\$0.000000 | +0.00% / +0.00% | 在确定性启发式 `MockClassifier` 下未触发 `<0.6` 概率分支；单元测试 `TestAlgoEvalAblationsRespondToSingleFactorToggles` 注入 `confidence=0.45` 的 `complex_reasoning` 样本后，关闭阈值严格表现为 Strong 占比上升、总费用增加，证实机制有效但真实概率分布效果仍待接入 `JEV_TYPESAFE_API_KEY` 实测复跑。 |

## 5. 真实 TypeSafe Jev（`jev-1.14.0`）线上 210 题实测与单因素消融

在获用户预算授权后，使用 `POST https://api.typesafe.ai/v1/systemone`（模型 `jev-1.14.0`）对同一 `210` 条数据集完成真实线上分类调用（总计 `123,566` 输入 tokens，真实 Jev 路由费 **`$0.005299`**，HTTP 实测延迟 `p50=79.3 ms / p95=137.6 ms / max=168.0 ms`），并将真实分类响应固化至 [`eval/datasets/jev_real_classifications_v1.json`](../../eval/datasets/jev_real_classifications_v1.json) 供无网零成本复现：

```bash
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY bash -c '
  ./bin/jevctl algo-eval -classifier real-replay -split dev  -out eval/out/algo-real-dev
  ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test
  ./bin/jevctl algo-eval -classifier real-replay -split all  -out eval/out/algo-real-all
'
```

### 5.1 真实 Jev 在锁定测试集（`split=test`，134 公共 / 140 完整）与全量集（204 / 210）对比

| 数据切分与基线 | A:单标签Acc / Macro-F1 | B:工程断言 | C:EM / JSON / IFEval | D:任务正确率 | D:总费用(含Jev) | D:每正确任务成本 | D:延迟p50/p95(ms) | 完整集正确率 / 费用 |
|---|---|---|---:|---:|---:|---:|---|---|
| `test (134)` · `static` | 22.4% / 0.119 | 100.0% | 83.8% / 85.7% / 67.5% | 79.1% | \$0.020048 | \$0.000189 | 331.0 / 588.0 | 80.0% / \$0.028172 |
| `test (134)` · `jev`（启发式 Mock） | 48.5% / 0.479 | 100.0% | 85.0% / 100.0% / 75.0% | 83.6% | \$0.048213 | \$0.000430 | 334.0 / 1081.0 | 82.9% / \$0.049715 |
| **`test (134)` · `jev`（真实 `jev-1.14.0`）** | **81.3% / 0.819** | **100.0%** | **92.5% / 100.0% / 75.0%** | **88.1%** | **\$0.082733** | **\$0.000701** | **418.0 / 1328.0** | **88.6% / \$0.093143** |
| `all (204)` · `static` | 24.0% / 0.153 | 100.0% | 86.9% / 81.8% / 63.3% | 79.4% | \$0.035881 | \$0.000221 | 324.0 / 625.0 | 80.0% / \$0.044005 |
| **`all (204)` · `jev`（真实 `jev-1.14.0`）** | **80.9% / 0.819** | **100.0%** | **95.1% / 100.0% / 70.0%** | **88.2%** | **\$0.133083** | **\$0.000739** | **417.0 / 1343.0** | **88.6% / \$0.143493** |

- **核心收益（`test` 公共子集 `134` 条）**：
  - 分类质量较 `MockClassifier` 大幅提升：单标签准确率从 `48.5%` 跃升至 **`81.3%`**（Macro-F1 `0.479 -> 0.819`，歧义题 15 条可接受多标签命中率 `86.7%`，Complexity MAE `0.808`）；
  - 路由任务正确率较 `static` 规则（`79.1%`）提高 **`+8.96` 个百分点**至 **`88.1%`**（EM 精确匹配从 `83.8%` 升至 **`92.5%`**），且总费用 `$0.082733` 较全量 `claude-sonnet-4-6`（`$0.117054`）节省 **`29.3%`**，较全量 `claude-opus-4-6`（`$0.196215`）节省 **`57.8%`**。
- **真实 Jev 6×6 混淆矩阵（`split=test`，134 条）**：
  - 各类召回率：`chitchat=100.0%`、`simple_qa=100.0%`、`rewrite_summarize=69.7%`、`extraction=77.8%`、`coding=44.4%`、`complex_reasoning=95.7%`（`dev=70` 条单标签 Acc `80.0%` / Macro-F1 `0.817`）。

| Gold \ Pred | `chitchat` | `simple_qa` | `rewrite_summarize` | `extraction` | `coding` | `complex_reasoning` |
|---|---:|---:|---:|---:|---:|---:|
| `chitchat` | 17 | 0 | 0 | 0 | 0 | 0 |
| `simple_qa` | 0 | 25 | 0 | 0 | 0 | 0 |
| `rewrite_summarize` | 0 | 10 | 23 | 0 | 0 | 0 |
| `extraction` | 0 | 1 | 0 | 14 | 3 | 0 |
| `coding` | 0 | 10 | 0 | 0 | 8 | 0 |
| `complex_reasoning` | 0 | 0 | 0 | 0 | 1 | 22 |

### 5.2 真实 `jev-1.14.0` 下的三项单因素最小消融

| 消融项 | 变动单因素 | `test` (134) 正确率 / 费用变化 | `all` (204) 正确率 / 费用变化 | Strong 占比变化 (`test` / `all`) | 实测现象与归因 |
|---|---|---|---|---|---|
| **Ablation 1: Full Jev vs Static** | 路由决策器（真实 Jev → 静态规则） | **-8.96%** / **-\$0.062685** | **-8.83%** / **-\$0.097202** | -10.45% / -10.30% | 真实 Jev 显著提升了重复杂题路由精度，EM 由 `83.8%` 升至 `92.5%`。 |
| **Ablation 2: Disable Complexity Upgrade** | `disable_complexity_upgrade`: `false -> true` | +0.00% / +\$0.000000 | +0.00% / +\$0.000000 | +0.00% / +0.00% | 实测 `210` 题 `jev-1.14.0` 加权 `complexity.score` 分布为 `[0.000, 2.960]`（`< 3.0`，其中 `>= 2.0` 有 `18` 题），因此默认阈值 `3` 从未被触发；说明若要启用复杂度升档机制，后续需基于 `dev` 集把 `complexity_strong_threshold` 校准至 `2.0` 区间。 |
| **Ablation 3: Disable Low-Probability Fallback** | `probability_threshold`: `0.6 -> 0` | **+0.00% / +\$0.007655** | **+1.47% / +\$0.009942** | **+2.24% / +1.96%** | 真实线上共有 **`30 / 210`（14.3%）** 样本（多为歧义指令或 IFEval 复合约束）主类别概率 `< 0.6`。在 `test` 集上保留 `0.6` 回退门槛拦截了低把握升档，零精度损失下节省 `$0.007655` 与 `2.24%` Strong 调用；在 `all` 集（含 `dev` 上 3 条 IFEval）则体现了 `+1.47%` 正确率与 `+$0.009942` 花费之间的真实权衡。 |

## 6. 局限性与已测/未测边界

1. 上述第 1–4 节数据对应离线 `jev.MockClassifier` 基线；第 5 节的 A/B/D 层路由决策与耗时、费用均来自**真实 TypeSafe Jev（`jev-1.14.0`）线上实测**。
2. C/D 层各候选大模型（`gpt-4o-mini`、`claude-sonnet-4-6`、`claude-opus-4-6`、`local-8b`）在 `210` 题上的输出内容与单题得分仍取自确定性客观画像 `model_eval_profiles.json`（端到端单条真实大模型调用已在 `docs/validation/real-external-verification.md` 验证，`210 × 5` 全量真人模型推理评估因成本可控策略不在本轮扩展）。
3. 真实 Jev 线上对中文 `coding` 与部分带指令格式文本仍有约 `44.4%–48.3%` 召回（常落入 `simple_qa`），但已远优于启发式规则，且 `coding -> simple_qa` 可由后续 `task_type` prompt 优化或 `static` 规则微调继续改进。
