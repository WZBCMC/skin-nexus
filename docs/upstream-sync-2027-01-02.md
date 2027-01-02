# 上游 SkinNexus 修复与同步说明（截至 2027-01-02）

> 面向：`WZBCMC/skin-nexus` 下游维护者
> 上游仓库：`YimingZhanshen/skin-nexus`
> 上游 `main`：`1ddb769`（2027-01-02 16:49 +0800，基于 v0.7.0）
> 下游 `fork/main`：`9f99d52`（2027-01-02 05:37 +0800）
> 共同基点：`8b27eea`（下游 V4 界面改版已在上游）

## 0. 差异概览

- 上游 `main` 比下游 `fork/main` 多 **20 个提交**（13 个修复/文档提交 + 7 个合并提交）。
- 下游 `fork/main` 只多 1 个提交：`9f99d52 fix(oidc): 设备码验证链接补回 issuer，恢复为绝对地址`。该提交的 `provider.go` / `contract_test.go` 实际改动与上游 `e168048` **完全一致**，只是提交哈希不同；同步时无需重复处理这一项。
- 上游之后完成的全部审计修复位于 `ae51371`（配套 `534ea83`、`1ddb769`），下游目前**尚未包含**。

## 1. 必须同步的安全与功能修复

### 1.1 全链路审计修复（`ae51371` + `534ea83` + `1ddb769`）

#### OIDC / 令牌

- 删除角色（管理员或玩家自助）会在同一事务中吊销绑定该角色的 OIDC access / refresh 授权；此前 `selected_pid` 被清空后旧令牌仍可进服或换角色。legacy `ygg_tokens` 行为保持原样。
- `/oauth/revoke` 现在能正确撤销 refresh token（此前只查 access 表，refresh 永远撤不掉）。
- `/oauth/introspect` 对已撤销或过期的 access 返回 `active:false`，并补齐 scope、client_id、username、token_type 等字段。
- 设备码兑换：
  - 设备码不再在客户端认证前被提前消费；
  - 已批准的设备码过期后不可再兑换；
  - 批准时校验所选角色归属当前用户；
  - 多角色必须选角；单角色自动绑定；零角色拒绝（页面按钮、无 JS 回退页与直接 API 同规则）；
  - 批准、过期、单次消费改为原子校验；令牌响应失败会恢复设备记录。
- 刷新令牌：
  - 保留原始 `auth_time`，不再每次 refresh 重置为当前时间；
  - 已绑定角色的 refresh 不能改绑到另一个角色（未绑定旧令牌首次刷新仍可选角）；
  - refresh 轮换与 ID token 签发失败时执行补偿：删除未交付的新 refresh、恢复旧 refresh、撤销未交付的 access，不再吃掉 grant。
- 邮箱验证门禁统一到 `/api/yggdrasil/validate`，与 Join 行为一致。
- 网页退出登录、修改密码、重置密码、管理员重置/删除用户时同步吊销 OIDC 授权。
- 新增后台清理任务 `PurgeExpiredOIDC`，定期删除过期 access / refresh / device 记录和失效授权请求。
- `userinfo` 响应补 `aud` 字段，满足 WZBC Launcher `YggdrasilConnectClaims` 反序列化。
- `id_token` / userinfo 的 `availableProfiles`、`selectedProfile` 按 scope 输出：
  - 带 `Yggdrasil.PlayerProfiles.Select`：输出 `availableProfiles`，已绑定时再输出 `selectedProfile`；
  - 仅带 `Yggdrasil.PlayerProfiles.Read`：只输出 `availableProfiles`；
  - 两者都不带：不输出档案 claims。

#### 启动器进服契约

- 经 `/api/yggdrasil` 使用的 OAuth access token 现在必须**同时**带 `Yggdrasil.Server.Join` 和 `Yggdrasil.PlayerProfiles.Select`。只带 `Server.Join` 的旧令牌会被拒绝。
- `sessionserver/join` 拒绝未绑定角色（`selectedProfile` 为空、为 0 或角色已删除）的令牌，不能再借未绑定令牌顶替任意自有角色；传入角色与绑定角色不一致同样拒绝（403 `ForbiddenOperationException`）。
- 设备码授权绑定角色后才能签发可用于进服的令牌；启动器需按正常流程重新登录/选角。

#### 网页账号安全

- Passkey 注册与登录改为 `VerificationRequired`（必须 UV，如指纹、面容、Windows Hello）。无 UV 断言会被拒绝，也不会再跳过已启用的两步验证。
- 仅修改昵称、重复提交当前邮箱不再清除 `email_verified`；只有邮箱真正变更时才重置。
- 敏感操作接入独立限流（按账号+动作）：TOTP setup / enable / disable / backup codes、reauth、修改密码。
- 关闭 TOTP 后撤销其他设备会话；清理失败明确返回错误并写审计。
- 修改/重置密码后的撤销顺序调整：密码哈希先完成，重置令牌在单事务中消费并写入新密码；随后撤销 Yggdrasil 令牌、其他会话、OIDC 令牌。任一撤销失败返回 HTTP 500（带 `password_changed:true`，逐项审计），不再假报成功。

#### 插件、管理事件与数据生命周期

- 插件路由请求体错误修正：仅真正超过 bodyLimit 才返回 `413 plugin.body_too_large`；非法 JSON、尾随额外内容返回 `400 plugin.body_invalid`。
- 插件 account bridge：未认证/无权限/bridge 不可用返回正常 `{ok:false}` 错误信封而不是抛 503；非 `AccountError` 的内部错误不再把 `err.Error()`（可能含 SQL/连接地址）透传给插件，只记日志并返回 `internal error`。
- 管理端改名、删除角色成功后会发布 `player.renamed` / `player.deleted` 事件；管理员换绑角色归属前新增 `player.owner.check` guard（需要拦截的插件可声明该 guard）。
- 新增回归测试 **18 个测试文件**，包含启动器契约测试、OIDC 生命周期/补偿、Passkey UV、邮箱验证、限流、改密撤销、插件错误响应、管理端事件等。
- 文档同步：`docs/CHANGELOG.md`、`docs/compat-matrix.md`、`docs/deploy.md`、`docs/launcher-api.md`、`docs/plugin-spec.md`、`docs/handbook/事件总线与钩子.md`、中英文 README；前端只补审计动作中文/英文标签。

### 1.2 其他修复与优化（共同基点之后）

| 提交 | 类型 | 内容 |
|---|---|---|
| `a4a46cf` | 修复 | 主题包启动扫描/资源解析只接受大小写精确匹配的普通文件，拒绝目录与符号链接 |
| `7ecc35b` | 修复 | 无脚本版皮肤库列表的披风卡片改用 `/textures/<hash>`，不再请求必然 404 的 `/preview/<tid>` |
| `4897ff2` | 修复/优化 | 头像预览补画皮肤外层（夹克、袖口、裤腿）；`RenderVersion` 升至 `"6"` 以刷新缓存 |
| `c89a4d7` | 修复 | 举报处置接口 resolve / dismiss / hide 支持可选 `reason`，写入同一条审计 detail |
| `8373506` | 文档 | 竞品源码快照刷新至 2026-12-31，同步协议侧增量（仅文档） |
| `1ffac9b` | 文档/主题 | 官方主题适配 V4 外壳：azure-glass 4.1.0、ember-forge 1.1.0、verdigris-atelier 1.1.0（分发仓库 themes/） |
| `e168048` | 修复 | OIDC 设备码 `verification_uri` 恢复绝对地址（下游 `9f99d52` 已等价包含） |

### 1.3 启动器对接插件 1.0.2（配套插件市场仓库，待发布）

- 位于插件市场仓库（`plugins-dist`）的 `launcher-api`，不是主仓库 `main` 的一部分；目前准备在独立分支，尚未发布。
- 修复内容：业务错误码不再一律映射为 500；保留 `details` 字段；`textureId` 严格校验（缺省/null/非整数不会静默清皮肤）。
- 涉及文件：`index.js`、`plugin.json`、`market.json`、`openapi.yaml`、`LAUNCHER-API.md`；发布后请下游同步插件版本。
- 主仓库内已同步的是测试夹具 `server/internal/plugin/testdata/launcher-api/`，随 `ae51371` 更新。

## 2. 上游通用发行版的取舍（合并前请先看）

上游为通用发行版，合并下游 V4 之后又做了以下调整。它们可能和下游当前 `fork/main` 的定制直接冲突：

| 上游提交 | 上游做了什么 | 对下游的影响 |
|---|---|---|
| `5ef1eee`（PR #49） | 移除「校外邀请码申请与审核」全部前后端、DDL、文档、配置（29 文件，约 -2206 行） | 下游 `fork/main` 仍保留该功能（来自 `5f5aa07`）。直接合并上游会删除它；若要保留，需在合并时重新保留这些下游文件/路由。上游不会自动删已存在的 `invite_applications` / `invite_nonces` 表；迁移文件 `0041_invite_applications.sql` 仅从代码库移除。 |
| `407563d`（PR #51） | 删除 `examples/themes/wzbc-campus/`，改为虚构插画样例 `examples/themes/sample-gallery/` | 下游仍保留校园样例与素材；合并时不要用上游删除覆盖下游主题，或保留为下游独立样例。上游的 `sample-gallery` 可另加入。 |
| `3e3a054`（PR #50） | 首页中文标语恢复通用自托管表述，不再带社团名称/口号 | 下游若继续使用自定义标语，合并后需保留自己的文案和 `landing_hero_test.go` / `zh-CN.json`。 |
| `ffbfb48`（PR #48） | 上游已合并下游 V4 界面改版（到 `8b27eea`：四天色、更衣间、场景合影、主题包背景/标志等） | 下游已有的 V4 历史已经在上游共同祖先里，不需要再次同步；上游之后仅补了主题适配。 |

## 3. 建议的同步方式

### 方案 A（推荐）：合并 `upstream/main`，再恢复下游专属定制

1. 从下游 `fork/main` 拉同步分支，合并上游 `main`（`1ddb769`）。
2. 重点冲突文件（预计集中在通用发行版取舍处）：
   - 邀请码申请：`server/cmd/skin-nexus/main.go`、`server/internal/adminapi/{adminapi.go,invite_applications*}`、`server/internal/store/{invitation.go,invite_applications*}`、`server/migrations/{mysql,postgres,sqlite}/0041_invite_applications.sql`、`web/src/{App.vue,api.js,components/AdminPanel.vue,components/admin/InviteApplicationsView*,inviteApplication.js,locales/*.json,pages/NotificationsPage.vue}`、`docs/invite-applications.md`、`docs/deploy.md`、`docs/migration.md`、`README*`。
   - 样例主题：`examples/themes/wzbc-campus/`、`examples/themes/sample-gallery/`、`server/internal/theme/pictures_test.go`、`docs/theme-spec.md`。
   - 首页标语：`server/internal/webi18n/catalogs/zh-CN.json`、`server/cmd/skin-nexus/landing_hero_test.go`、`README*`。
   - OIDC 重复提交：下游 `9f99d52` 与上游 `e168048` 代码等价，冲突时保留任一即可。
3. 以 `git diff 8b27eea..origin/main` 或上游 `docs/CHANGELOG.md` 2027-01-01～2027-01-02 条目核对没有漏项。

### 方案 B：只挑修复提交（保留下游现有文档/功能）

```text
git cherry-pick a4a46cf 7ecc35b 4897ff2 c89a4d7 ae51371 534ea83 1ddb769
```

- 跳过 `e168048`（下游 `9f99d52` 已有等价修复）。
- `8373506`、`1ffac9b` 为文档/主题说明，可选择。
- 不想跟随上游去除社团定制，就不要 cherry-pick `5ef1eee`、`407563d`、`3e3a054`。
- `ae51371` 也修改了 `docs/CHANGELOG.md`、中英文 README、`docs/deploy.md` 等文档，cherry-pick 时需要按下游文档风格解决冲突。
- `534ea83`（gofmt）与 `1ddb769`（修复测试替身数据竞争）是 `ae51371` 的配套测试修复，建议一起带入。

### 合并后验证

```bash
cd server
gofmt -l .
go build ./...
go vet ./...
go test ./... -count=1

cd ../web
npm test
npm run build

cd ..
node scripts/check-docs.mjs
node scripts/check-locales.mjs
```

上游验证结果：`go build ./...`、`go vet ./...`、`go test ./... -count=1` 全部通过；`node scripts/check-docs.mjs`、`node scripts/check-locales.mjs` 通过；`web` 的 `npm test` 与 `npm run build` 通过；CI 通过；线上 `main@1ddb769` 已实测登录→设备审批→refresh→revoke→validate→join→userinfo 全流程。

## 4. 升级/发布注意

- **启动器令牌**：仅申请 `Yggdrasil.Server.Join` 而未申请 `Yggdrasil.PlayerProfiles.Select` 的令牌将不能再用于 `/api/yggdrasil`；请使用 SJMCL / WZBC Launcher 的标准 scope，或引导用户重新登录。
- **删角**：删除被启动器绑定的角色后，该角色对应的 OIDC 授权立即失效，启动器需要重新登录选角；其他角色授权不受影响。
- **Passkey**：只有完成 UV 的通行密钥登录才允许跳过 TOTP；不支持 UV 的认证器将无法完成登录。
- **文档与版本**：上游仍为 v0.7.0 之上第 92 个提交（`v0.7.0-92-g1ddb769`）；本轮未发新 tag。请按下游分支发布节奏选取合并点。
- **插件市场**：`launcher-api` 1.0.2 尚在配套仓库独立分支，发布后再更新下游使用的插件版本；在那之前下游若仍用 1.0.1，会存在业务错误码映射为 500 和非法 `textureId` 静默清皮肤的问题。
