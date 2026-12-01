# 云端全栈部署分平台配置文件说明（`config/cloud/`）

本目录为“后端硬核 + 全栈高展示力（Cloudflare 控制面 + Go Containers + Supabase Postgres + Upstash Redis + Better Auth + Resend）”提供**分平台模板与本地密钥隔离管理**。

## 1. 安全铁律

- **`.example.yaml`**：只保留结构说明与占位符，随代码提交至 Git。
- **`.local.yaml`**：你的私有真实凭据文件（`chmod 600`），已被根目录 [`.gitignore`](../../.gitignore) 与 [`.dockerignore`](../../.dockerignore) **严格忽略**，绝不会进入 Git 仓库或 Docker 镜像层。

## 2. 六个分平台配置清单

| 平台 | 模板文件 | 本地私有文件 | 是否支持 CLI 登录 | 必填核心凭据 |
|---|---|---|---|---|
| **Cloudflare** | [`cloudflare.example.yaml`](cloudflare.example.yaml) | `cloudflare.local.yaml` | **是**（`npx wrangler@latest login`） | `account_id`（域名/R2 Token 可选） |
| **Supabase Postgres** | [`supabase.example.yaml`](supabase.example.yaml) | `supabase.local.yaml` | 管理端支持 `npx supabase@latest login` | `project_ref`、`session_pooler_url` (`5432`)、`transaction_pooler_url` (`6543`) |
| **Upstash Redis** | [`upstash.example.yaml`](upstash.example.yaml) | `upstash.local.yaml` | 否（网页控制台复制） | `rest_url`、`rest_token`、`redis_tls_url` |
| **Better Auth / GitHub** | [`auth.example.yaml`](auth.example.yaml) | `auth.local.yaml` | 否 | `better_auth_secret`（脚本自动生成）+ GitHub OAuth `client_id` / `client_secret` |
| **Resend（可选邮件）** | [`resend.example.yaml`](resend.example.yaml) | `resend.local.yaml` | 否 | 可选，默认 `enabled: false` |
| **Go 云网关核心** | [`ai-gateway.example.yaml`](ai-gateway.example.yaml) | `ai-gateway.local.yaml` | 否 | `byok_master_key`（脚本自动生成）+ `jev.api_key` |

## 3. 一键初始化与脱敏就绪检查

```bash
# 首次初始化全部 *.local.yaml（0600 权限，并自动生成本地随机加密密钥）
./scripts/dev/check-cloud-configs.sh --init

# 填完网页拿到的凭据后，检查就绪状态（只输出 READY / TODO，绝不打印密钥明文）
./scripts/dev/check-cloud-configs.sh
```
