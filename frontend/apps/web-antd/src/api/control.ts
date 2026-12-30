import { requestClient } from '#/api/request';

/** RequestClient has no dedicated patch() helper; route PATCH through request(). */
function patchRequest<T = any>(url: string, data?: any): Promise<T> {
  return requestClient.request<T>(url, { data, method: 'PATCH' });
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

const ERROR_TEXT: Record<string, string> = {
  'agent member already exists': '该用户已经是 Agent 成员',
  'agent must keep at least one owner': 'Agent 必须保留至少一位 Owner',
  'agent name required': 'Agent 名称不能为空',
  'bad json': '请求数据格式错误',
  'bot account already bound to another agent': '该机器人账号已绑定到其他 Agent',
  'forbidden': '无权限执行该操作',
  'forbidden: root only': '仅 root 可执行该操作',
  'group has members': '该用户组下仍有用户，无法删除',
  'im identity already bound to another user': '该 IM 身份已绑定到其他账号',
  'invite code exhausted or expired': '邀请码已用尽或已过期',
  'invite code invalid or revoked': '邀请码无效或已吊销',
  'invalid credentials': '用户名或密码错误',
  'invalid username or password': '用户名或密码错误',
  'password confirmation required or invalid': '密码二次确认失败，请检查当前账号密码',
  'quota exceeded': '已超出配额限制',
  'registration mode is closed': '当前未开放自助注册（可能需要邀请码或管理员开启注册）',
  'root cannot be deleted or demoted': 'root 账号不可删除或降级',
  'root cannot be disabled': 'root 账号不可禁用',
  'sandbox target already exists': '同名 SSH 沙盒目标已存在',
  'token already used': '令牌已被使用',
  'token expired': '令牌已过期',
  'token invalid': '令牌无效',
  'user already exists': '用户名已存在',
  'user is disabled': '账号已被禁用，请联系管理员',
  'user is pending approval': '账号正在等待管理员审批',
  'user not found': '用户不存在',
  'username required': '用户名不能为空',
};

/**
 * Turn an axios/backend error into a friendly Chinese message. The backend
 * mirrors the HTTP status and puts the reason into `msg`.
 */
export function apiErrorMessage(e: any, fallback = '操作失败'): string {
  const status: number | undefined = e?.response?.status;
  const raw: string =
    e?.response?.data?.msg ||
    e?.response?.data?.error ||
    e?.response?.data?.message ||
    e?.msg ||
    e?.message ||
    '';
  const lower = String(raw).toLowerCase();
  let text = raw;
  for (const [key, value] of Object.entries(ERROR_TEXT)) {
    if (lower === key || lower.startsWith(`${key}:`) || lower.includes(key)) {
      text = value + (lower.startsWith(`${key}:`) ? raw.slice(key.length) : '');
      break;
    }
  }
  if (status === 401) {
    return text && text !== 'unauthorized' ? text : '登录已过期，请重新登录';
  }
  if (status === 403) {
    if (/csrf/i.test(raw)) return `请求被拒绝（CSRF 校验失败）：${raw || '请刷新页面后重试'}`;
    return `无权限：${text || '当前账号没有执行该操作的权限'}`;
  }
  if (!text && status === 404) return `资源不存在${raw ? `：${raw}` : ''}`;
  return text || fallback;
}

// ---------------------------------------------------------------------------
// types
// ---------------------------------------------------------------------------

export type RegistrationMode = 'closed' | 'im_auto' | 'invite' | 'open';

export interface RegistrationSettings {
  id?: number;
  mode: RegistrationMode | string;
  require_approval: boolean;
  im_require_approval: boolean;
  default_group: string;
  im_default_group: string;
  updated_by?: number;
  updated_at?: string;
}

export interface InviteCode {
  id: number;
  code: string;
  created_by: number;
  max_uses: number;
  used_count: number;
  expires_at?: null | string;
  revoked_at?: null | string;
  note: string;
  created_at: string;
}

export interface IMIdentity {
  id: number;
  user_id: number;
  platform: string;
  im_user_id: string;
  nickname: string;
  verified: boolean;
  bound_at: string;
}

export interface IMIdentityInput {
  platform?: string;
  im_user_id?: string;
  nickname?: string;
  token?: string;
}

export interface UserListRow {
  /** DB account id (legacy file mode may not have one) */
  id?: number;
  name: string;
  group: string;
  bindings?: Array<{ adapter: string; nickname?: string; userID: string }>;
  createdAt?: string;
  hasPassword?: boolean;
  displayName?: string;
  disabled?: boolean;
  status?: string;
  isRoot?: boolean;
}

export interface UserDetail {
  id: number;
  username: string;
  name?: string;
  display_name: string;
  group: string;
  is_root: boolean;
  disabled: boolean;
  status: string;
  created_at?: string;
  updated_at?: string;
  last_login_at?: null | string;
  has_password?: boolean;
  im_identities?: IMIdentity[];
}

export interface UserPatchInput {
  display_name?: string;
  group?: string;
  role?: string;
  password?: string;
  disabled?: boolean;
  status?: string;
  is_root?: boolean;
}

export interface GroupInfo {
  name: string;
  perms: string[];
  builtIn?: boolean;
  builtin?: boolean;
  rotation?: boolean;
}

export interface AuditLogRow {
  id: number;
  actor_id: number;
  actor: string;
  agent_id: number;
  action: string;
  target_type: string;
  target_id: string;
  detail: string;
  ip?: string;
  created_at: string;
}

export interface AgentView {
  id: number;
  name: string;
  description: string;
  owner_user_id: number;
  role: 'admin' | 'owner' | 'viewer' | string;
  config: Record<string, any>;
  created_at?: string;
  updated_at?: string;
}

export interface MemberView {
  user_id: number;
  username: string;
  display_name: string;
  role: string;
  created_at?: string;
}

export interface BotView {
  id: number;
  agent_id: number;
  adapter: string;
  platform: string;
  bot_id: string;
  config: Record<string, any>;
  enabled: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface GroupModelView {
  provider: string;
  base_url: string;
  model: string;
  api_key: string;
  has_api_key: boolean;
}

export interface GroupSettingView {
  id: number;
  agent_id: number;
  platform: string;
  group_id: string;
  version: number;
  settings: Record<string, any>;
  model: GroupModelView;
  updated_by?: number;
  created_at?: string;
  updated_at?: string;
}

export interface GroupModelInput {
  provider?: string;
  base_url?: string;
  model?: string;
  api_key?: string;
  clear_api_key?: boolean;
}

export interface GroupSettingInput {
  settings: Record<string, any>;
  model?: GroupModelInput;
  token?: string;
  im_user_id?: string;
  platform_role?: string;
}

export interface SandboxView {
  id: number;
  agent_id: number;
  name: string;
  host: string;
  port: number;
  user: string;
  auth_type: string;
  private_key?: string;
  password?: string;
  has_private_key: boolean;
  has_password: boolean;
  working_dir: string;
  allow_network: boolean;
  allowed_tools: string[];
  enabled: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface SandboxInput {
  name?: string;
  host?: string;
  port?: number;
  user?: string;
  auth_type?: string;
  private_key?: string;
  password?: string;
  working_dir?: string;
  allow_network?: boolean;
  allowed_tools?: string[];
  enabled?: boolean;
}

// ---------------------------------------------------------------------------
// registration settings & invites (root)
// ---------------------------------------------------------------------------

export async function getRegistrationSettingsApi() {
  return requestClient.get<RegistrationSettings>('/registration/settings');
}

export async function updateRegistrationSettingsApi(
  data: Partial<RegistrationSettings>,
) {
  return requestClient.put<RegistrationSettings>(
    '/registration/settings',
    data,
  );
}

export async function getInvitesApi() {
  return requestClient.get<InviteCode[]>('/invites');
}

export async function createInviteApi(data: {
  expires_at?: string;
  max_uses?: number;
  note?: string;
  ttl_hours?: number;
}) {
  return requestClient.post<InviteCode>('/invites', data);
}

export async function revokeInviteApi(id: number) {
  return requestClient.post<InviteCode>(`/invites/${id}/revoke`);
}

export async function deleteInviteApi(id: number) {
  return requestClient.delete<{ ok: boolean }>(`/invites/${id}`);
}

// ---------------------------------------------------------------------------
// current user's IM identities
// ---------------------------------------------------------------------------

export async function getMyIMIdentitiesApi() {
  return requestClient.get<IMIdentity[]>('/me/im-identities');
}

export async function bindMyIMIdentityApi(data: IMIdentityInput) {
  return requestClient.post<IMIdentity>('/me/im-identities', data);
}

export async function unbindMyIMIdentityApi(platform: string, imUserID: string) {
  return requestClient.delete<{ ok: boolean }>(
    `/me/im-identities/${encodeURIComponent(platform)}/${encodeURIComponent(imUserID)}`,
  );
}

export async function mergeMyIMIdentityApi(data: IMIdentityInput) {
  return requestClient.post<IMIdentity>('/me/im-identities/merge', data);
}

// ---------------------------------------------------------------------------
// users / groups / sessions (root or admin permission)
// ---------------------------------------------------------------------------

export async function getUsersApi() {
  return requestClient.get<UserListRow[]>('/users');
}

export async function getUserApi(id: number | string) {
  return requestClient.get<UserDetail>(`/users/${encodeURIComponent(String(id))}`);
}

export async function createUserApi(data: {
  group?: string;
  name: string;
  password?: string;
}) {
  return requestClient.post<Record<string, any>>('/users', data);
}

export async function patchUserApi(id: number | string, data: UserPatchInput) {
  return patchRequest<Record<string, any>>(
    `/users/${encodeURIComponent(String(id))}`,
    data,
  );
}

export async function disableUserApi(id: number | string) {
  return requestClient.post<Record<string, any>>(
    `/users/${encodeURIComponent(String(id))}/disable`,
  );
}

export async function enableUserApi(id: number | string) {
  return requestClient.post<Record<string, any>>(
    `/users/${encodeURIComponent(String(id))}/enable`,
  );
}

export async function approveUserApi(
  id: number | string,
  status: string = 'active',
) {
  return requestClient.post<Record<string, any>>(
    `/users/${encodeURIComponent(String(id))}/approve`,
    { status },
  );
}

export async function resetUserPasswordApi(
  id: number | string,
  password: string,
) {
  return requestClient.post<Record<string, any>>(
    `/users/${encodeURIComponent(String(id))}/reset-password`,
    { password },
  );
}

export async function getUserIMIdentitiesApi(id: number | string) {
  return requestClient.get<IMIdentity[]>(
    `/users/${encodeURIComponent(String(id))}/im-identities`,
  );
}

export async function bindUserIMIdentityApi(
  id: number | string,
  data: { im_user_id: string; nickname?: string; platform: string },
) {
  return requestClient.post<IMIdentity>(
    `/users/${encodeURIComponent(String(id))}/im-identities`,
    data,
  );
}

export async function unbindUserIMIdentityApi(
  id: number | string,
  platform: string,
  imUserID: string,
) {
  return requestClient.delete<{ ok: boolean }>(
    `/users/${encodeURIComponent(String(id))}/im-identities/${encodeURIComponent(platform)}/${encodeURIComponent(imUserID)}`,
  );
}

/** Legacy endpoint: delete user by username (root cannot be deleted). */
export async function deleteLegacyUserApi(name: string) {
  return requestClient.delete<{ ok: boolean }>(
    `/users/${encodeURIComponent(name)}`,
  );
}

export async function getGroupsApi() {
  return requestClient.get<GroupInfo[]>('/groups');
}

export async function getSessionsApi() {
  return requestClient.get<Record<string, any>[]>('/sessions');
}

// ---------------------------------------------------------------------------
// audit logs & global policies
// ---------------------------------------------------------------------------

export interface AuditQuery {
  action?: string;
  actor_id?: number | string;
  agent_id?: number | string;
  limit?: number;
  offset?: number;
}

export async function getAuditLogsApi(params: AuditQuery = {}) {
  const clean: Record<string, any> = {};
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== null && v !== '') clean[k] = v;
  }
  return requestClient.get<AuditLogRow[]>('/audit-logs', { params: clean });
}

export type PolicyKey = 'quotas' | 'sandbox_policy';

export async function getPolicyApi(key: PolicyKey) {
  return requestClient.get<{ key: string; value: Record<string, any> }>(
    `/policies/${key}`,
  );
}

export async function updatePolicyApi(
  key: PolicyKey,
  value: Record<string, any>,
) {
  return requestClient.put<{
    key: string;
    ok: boolean;
    value: Record<string, any>;
  }>(`/policies/${key}`, value);
}

// ---------------------------------------------------------------------------
// agents
// ---------------------------------------------------------------------------

export async function getAgentsApi(params: { all?: number | string } = {}) {
  return requestClient.get<AgentView[]>('/agents', { params });
}

export async function createAgentApi(data: {
  config?: Record<string, any>;
  description?: string;
  name: string;
}) {
  return requestClient.post<AgentView>('/agents', data);
}

export async function getAgentApi(id: number | string) {
  return requestClient.get<AgentView>(`/agents/${encodeURIComponent(String(id))}`);
}

export async function patchAgentApi(
  id: number | string,
  data: {
    config?: Record<string, any>;
    confirm_password?: string;
    description?: string;
    name?: string;
    password?: string;
  },
) {
  return patchRequest<AgentView>(
    `/agents/${encodeURIComponent(String(id))}`,
    data,
  );
}

export async function deleteAgentApi(id: number | string) {
  return requestClient.delete<{ ok: boolean }>(
    `/agents/${encodeURIComponent(String(id))}`,
  );
}

export async function revealAgentConfigApi(
  id: number | string,
  password: string,
) {
  return requestClient.post<AgentView>(
    `/agents/${encodeURIComponent(String(id))}/config/reveal`,
    { password },
  );
}

export async function acceptAgentInviteApi(token: string) {
  return requestClient.post<MemberView>('/agents/invites/accept', { token });
}

// ---- members ----

export async function getAgentMembersApi(id: number | string) {
  return requestClient.get<MemberView[]>(
    `/agents/${encodeURIComponent(String(id))}/members`,
  );
}

export async function addAgentMemberApi(
  id: number | string,
  data: {
    role?: string;
    user?: string;
    user_id?: number | string;
    username?: string;
  },
) {
  return requestClient.post<MemberView>(
    `/agents/${encodeURIComponent(String(id))}/members`,
    data,
  );
}

export async function updateAgentMemberApi(
  id: number | string,
  userID: number | string,
  role: string,
) {
  return patchRequest<MemberView>(
    `/agents/${encodeURIComponent(String(id))}/members/${encodeURIComponent(String(userID))}`,
    { role },
  );
}

export async function removeAgentMemberApi(
  id: number | string,
  userID: number | string,
) {
  return requestClient.delete<{ ok: boolean }>(
    `/agents/${encodeURIComponent(String(id))}/members/${encodeURIComponent(String(userID))}`,
  );
}

export async function transferAgentApi(id: number | string, ref: string) {
  return requestClient.post<Record<string, any>>(
    `/agents/${encodeURIComponent(String(id))}/transfer`,
    /^\d+$/.test(ref) ? { user_id: ref } : { username: ref },
  );
}

export async function createAgentInviteApi(
  id: number | string,
  data: { role?: string; ttl_seconds?: number },
) {
  return requestClient.post<{
    agent_id: number;
    expires_at: string;
    purpose: string;
    role: string;
    token: string;
  }>(`/agents/${encodeURIComponent(String(id))}/invites`, data);
}

// ---- bots ----

export async function getAgentBotsApi(id: number | string) {
  return requestClient.get<BotView[]>(
    `/agents/${encodeURIComponent(String(id))}/bots`,
  );
}

export async function addAgentBotApi(
  id: number | string,
  data: {
    adapter: string;
    bot_id: string;
    config?: Record<string, any>;
    enabled?: boolean;
    platform: string;
  },
) {
  return requestClient.post<BotView>(
    `/agents/${encodeURIComponent(String(id))}/bots`,
    data,
  );
}

export async function updateAgentBotApi(
  id: number | string,
  botID: number | string,
  data: { config?: Record<string, any>; enabled?: boolean },
) {
  return patchRequest<BotView>(
    `/agents/${encodeURIComponent(String(id))}/bots/${encodeURIComponent(String(botID))}`,
    data,
  );
}

export async function deleteAgentBotApi(
  id: number | string,
  botID: number | string,
) {
  return requestClient.delete<{ ok: boolean }>(
    `/agents/${encodeURIComponent(String(id))}/bots/${encodeURIComponent(String(botID))}`,
  );
}

// ---- group overrides ----

export interface GroupAdminProof {
  im_user_id?: string;
  platform_role?: string;
  token?: string;
}

function proofQuery(proof?: GroupAdminProof) {
  const out: Record<string, string> = {};
  if (proof?.token) out.token = proof.token;
  if (proof?.im_user_id) out.im_user_id = proof.im_user_id;
  if (proof?.platform_role) out.platform_role = proof.platform_role;
  return out;
}

export async function getAgentGroupsApi(id: number | string) {
  return requestClient.get<GroupSettingView[]>(
    `/agents/${encodeURIComponent(String(id))}/groups`,
  );
}

export async function getAgentGroupApi(
  id: number | string,
  platform: string,
  groupID: string,
  proof?: GroupAdminProof,
) {
  return requestClient.get<GroupSettingView>(
    `/agents/${encodeURIComponent(String(id))}/groups/${encodeURIComponent(platform)}/${encodeURIComponent(groupID)}`,
    { params: proofQuery(proof) },
  );
}

export async function putAgentGroupApi(
  id: number | string,
  platform: string,
  groupID: string,
  data: GroupSettingInput,
) {
  return requestClient.put<GroupSettingView>(
    `/agents/${encodeURIComponent(String(id))}/groups/${encodeURIComponent(platform)}/${encodeURIComponent(groupID)}`,
    data,
  );
}

export async function deleteAgentGroupApi(
  id: number | string,
  platform: string,
  groupID: string,
  proof?: GroupAdminProof,
) {
  return requestClient.delete<{ ok: boolean }>(
    `/agents/${encodeURIComponent(String(id))}/groups/${encodeURIComponent(platform)}/${encodeURIComponent(groupID)}`,
    { params: proofQuery(proof) },
  );
}

export async function verifyAgentGroupAdminApi(
  id: number | string,
  platform: string,
  groupID: string,
  data: { im_user_id?: string; platform_role?: string },
) {
  return requestClient.post<{
    group_id: string;
    is_admin: boolean;
    platform: string;
    reason: string;
  }>(
    `/agents/${encodeURIComponent(String(id))}/groups/${encodeURIComponent(platform)}/${encodeURIComponent(groupID)}/verify-admin`,
    data,
  );
}

export async function revealAgentGroupApi(
  id: number | string,
  platform: string,
  groupID: string,
  password: string,
) {
  return requestClient.post<GroupSettingView>(
    `/agents/${encodeURIComponent(String(id))}/groups/${encodeURIComponent(platform)}/${encodeURIComponent(groupID)}/reveal`,
    { password },
  );
}

// ---- SSH sandboxes ----

export async function getAgentSandboxesApi(id: number | string) {
  return requestClient.get<SandboxView[]>(
    `/agents/${encodeURIComponent(String(id))}/sandboxes`,
  );
}

export async function getAgentSandboxApi(
  id: number | string,
  sandboxID: number | string,
) {
  return requestClient.get<SandboxView>(
    `/agents/${encodeURIComponent(String(id))}/sandboxes/${encodeURIComponent(String(sandboxID))}`,
  );
}

export async function createAgentSandboxApi(
  id: number | string,
  data: SandboxInput,
) {
  return requestClient.post<SandboxView>(
    `/agents/${encodeURIComponent(String(id))}/sandboxes`,
    data,
  );
}

export async function updateAgentSandboxApi(
  id: number | string,
  sandboxID: number | string,
  data: SandboxInput,
) {
  return patchRequest<SandboxView>(
    `/agents/${encodeURIComponent(String(id))}/sandboxes/${encodeURIComponent(String(sandboxID))}`,
    data,
  );
}

export async function deleteAgentSandboxApi(
  id: number | string,
  sandboxID: number | string,
) {
  return requestClient.delete<{ ok: boolean }>(
    `/agents/${encodeURIComponent(String(id))}/sandboxes/${encodeURIComponent(String(sandboxID))}`,
  );
}

export async function revealAgentSandboxApi(
  id: number | string,
  sandboxID: number | string,
  password: string,
) {
  return requestClient.post<SandboxView>(
    `/agents/${encodeURIComponent(String(id))}/sandboxes/${encodeURIComponent(String(sandboxID))}/reveal`,
    { password },
  );
}

// ---------------------------------------------------------------------------
// external plugin permissions
// ---------------------------------------------------------------------------

export interface ExternalPluginInfo {
  name: string;
  kind: string;
  version: string;
  path: string;
  status: string;
  requested_permissions: string[];
  granted_permissions: string[];
  missing_permissions?: string[];
  error?: string;
  reason?: string;
  loaded: boolean;
  reload_required?: boolean;
  message?: string;
  approved_by?: string;
  approved_at?: string;
  revoked_by?: string;
  revoked_at?: string;
  updated_at?: string;
  last_seen?: string;
}

export async function getExternalPluginsApi() {
  return requestClient.get<ExternalPluginInfo[]>('/plugins/external');
}

export async function grantExternalPluginPermissionsApi(
  name: string,
  permissions: string[],
) {
  return requestClient.post<ExternalPluginInfo>(
    `/plugins/external/${encodeURIComponent(name)}/permissions/grant`,
    { permissions },
  );
}

export async function revokeExternalPluginPermissionsApi(
  name: string,
  permissions: string[] = [],
) {
  return requestClient.post<ExternalPluginInfo>(
    `/plugins/external/${encodeURIComponent(name)}/permissions/revoke`,
    { permissions },
  );
}

export async function reloadExternalPluginsApi() {
  return requestClient.post<ExternalPluginInfo[]>('/plugins/external/reload');
}

// ---------------------------------------------------------------------------
// external plugin market
// ---------------------------------------------------------------------------

export interface PluginMarketSource {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
  default: boolean;
  added_at: string;
}

export interface PluginMarketAsset {
  url: string;
  sha256: string;
  size?: number;
}

export interface PluginMarketCatalogPlugin {
  id: string;
  name: string;
  description: string;
  version: string;
  kind: string;
  license?: string;
  permissions: string[];
  tags: string[];
  homepage?: string;
  platforms: Record<string, PluginMarketAsset>;
  source_id: string;
  source_name: string;
  installed: boolean;
  installed_version: string;
  update_available: boolean;
  platform: string;
  asset_available: boolean;
  asset?: PluginMarketAsset;
}

export interface PluginMarketSourceError {
  source_id: string;
  source_name: string;
  url: string;
  error: string;
}

export interface PluginMarketCatalog {
  plugins: PluginMarketCatalogPlugin[];
  source_errors: PluginMarketSourceError[];
  platform: string;
}

export interface PluginMarketInstalled {
  id: string;
  name?: string;
  kind?: string;
  version: string;
  source_id: string;
  asset: string;
  sha256: string;
  installed_at: string;
  path: string;
  enabled: boolean;
  file_exists: boolean;
  permission_status?: string;
  requested_permissions: string[];
  granted_permissions: string[];
  missing_permissions: string[];
  loaded: boolean;
  permission_pending: boolean;
  reload_required?: boolean;
  error?: string;
  reason?: string;
  message?: string;
}

export interface PluginMarketInstallResult {
  installed: PluginMarketInstalled;
  reloaded: boolean;
  reload_required: boolean;
  permission_pending: boolean;
  missing_permissions: string[];
  message: string;
}

export interface PluginMarketUninstallResult {
  ok: boolean;
  id: string;
  reloaded: boolean;
  reload_required: boolean;
  message: string;
}

export async function getPluginMarketSourcesApi() {
  return requestClient.get<PluginMarketSource[]>('/plugins/market/sources');
}

export async function addPluginMarketSourceApi(data: {
  name?: string;
  url: string;
}) {
  return requestClient.post<PluginMarketSource>('/plugins/market/sources', data);
}

export async function deletePluginMarketSourceApi(id: string) {
  return requestClient.delete<{ id: string; ok: boolean }>(
    `/plugins/market/sources/${encodeURIComponent(id)}`,
  );
}

export async function getPluginMarketCatalogApi(refresh = false) {
  return requestClient.get<PluginMarketCatalog>('/plugins/market/catalog', {
    params: refresh ? { refresh: '1' } : {},
  });
}

export async function getPluginMarketInstalledApi() {
  return requestClient.get<PluginMarketInstalled[]>(
    '/plugins/market/installed',
  );
}

export async function installPluginMarketPluginApi(data: {
  id: string;
  source_id?: string;
}) {
  return requestClient.post<PluginMarketInstallResult>(
    '/plugins/market/install',
    data,
  );
}

export async function updatePluginMarketPluginApi(data: {
  id: string;
  source_id?: string;
}) {
  return requestClient.post<PluginMarketInstallResult>(
    '/plugins/market/update',
    data,
  );
}

export async function uninstallPluginMarketPluginApi(id: string) {
  return requestClient.post<PluginMarketUninstallResult>(
    '/plugins/market/uninstall',
    { id },
  );
}

// ---------------------------------------------------------------------------
// model providers / models / task bindings (model_config.toml)
// ---------------------------------------------------------------------------

export interface ModelProvider {
  name: string;
  base_url: string;
  client_type: string;
  auth_type: string;
  auth_header_name: string;
  auth_header_prefix: string;
  auth_query_name: string;
  organization: string;
  project: string;
  model_list_endpoint: string;
  reasoning_parse_mode: string;
  tool_argument_parse_mode: string;
  default_headers: Record<string, string>;
  default_query: Record<string, string>;
  max_retry: number;
  timeout: number;
  retry_interval: number;
  key_cooldown: number;
  retry_max_interval: number;
  stream_idle_timeout: number;
  force_stream_mode: boolean;
  prompt_caching: boolean;
  anthropic_cache: boolean;
  has_api_key?: boolean;
  key_count?: number;
  key_masks?: string[];
  model_count?: number;
}

export interface ModelInfo {
  name: string;
  model_type: string;
  model_identifier: string;
  api_provider: string;
  price_in: number;
  cache_price_in: number;
  price_out: number;
  price_periods: Array<{
    start_time: string;
    end_time: string;
    price_in: number;
    price_out: number;
    cache_price_in: number;
  }>;
  temperature: number | null;
  send_temperature: boolean;
  max_tokens: number | null;
  context_length: number;
  force_stream_mode: boolean;
  visual: boolean;
  extra_params: Record<string, any>;
}

export interface ModelTaskConfig {
  model_list: string[];
  max_tokens: number;
  temperature: number;
  selection_strategy: string;
  hard_timeout: number;
  first_token_timeout: number;
}

export interface ModelConfigView {
  path: string;
  providers: ModelProvider[];
  models: ModelInfo[];
  tasks: Record<string, ModelTaskConfig>;
  stats?: Record<string, any>;
  reload_error?: string;
}

export interface ModelProviderPreset {
  id: string;
  label: string;
  description: string;
  provider_name: string;
  base_url: string;
  client_type: string;
  auth_type: string;
  auth_header_name: string;
  auth_header_prefix: string;
  auth_query_name?: string;
  requires_key: boolean;
  prompt_caching: boolean;
  anthropic_cache: boolean;
  suggested_models: string[];
  default_model: string;
  tags: string[];
  model_list_endpoint?: string;
}

export interface ModelProviderTestResult {
  ok: boolean;
  provider: ModelProvider;
  models: string[];
  count: number;
  latency_ms: number;
}

export interface ModelProviderTestInput {
  provider: Partial<ModelProvider>;
  api_key?: string;
  api_keys?: string[];
  clear_api_keys?: boolean;
}

export interface ModelProviderUpsertInput {
  provider: Partial<ModelProvider>;
  api_key?: string;
  api_keys?: string[];
  clear_api_keys?: boolean;
  models?: Array<Record<string, any>>;
  bind_tasks?: Record<string, string[]>;
  bind_primary_model?: string;
}

export interface ModelUpsertInput {
  name?: string;
  model_identifier: string;
  model_type?: string;
  api_provider: string;
  price_in?: number;
  cache_price_in?: number;
  price_out?: number;
  temperature?: number | null;
  send_temperature?: boolean;
  max_tokens?: number | null;
  context_length?: number;
  force_stream_mode?: boolean;
  visual?: boolean;
  extra_params?: Record<string, any>;
}

export interface ModelTaskUpdateInput {
  model_list?: string[];
  max_tokens?: number;
  temperature?: number;
  selection_strategy?: string;
  hard_timeout?: number;
  first_token_timeout?: number;
}

export async function getModelConfigApi() {
  return requestClient.get<ModelConfigView>('/model/config');
}

export async function getModelPresetsApi() {
  return requestClient.get<ModelProviderPreset[]>('/model/presets');
}

export async function testModelProviderApi(data: ModelProviderTestInput) {
  return requestClient.post<ModelProviderTestResult>(
    '/model/providers/test',
    data,
  );
}

export async function upsertModelProviderApi(data: ModelProviderUpsertInput) {
  return requestClient.post<ModelConfigView>('/model/providers', data);
}

export async function deleteModelProviderApi(name: string) {
  return requestClient.delete<ModelConfigView>(
    `/model/providers/${encodeURIComponent(name)}`,
  );
}

export async function upsertModelApi(data: ModelUpsertInput) {
  return requestClient.post<ModelConfigView>('/model/models', data);
}

export async function deleteModelApi(name: string) {
  return requestClient.delete<ModelConfigView>(
    `/model/models/${encodeURIComponent(name)}`,
  );
}

export async function updateModelTaskApi(
  task: string,
  data: ModelTaskUpdateInput,
) {
  return requestClient.put<ModelConfigView>(
    `/model/tasks/${encodeURIComponent(task)}`,
    data,
  );
}

export async function reloadModelConfigApi() {
  return requestClient.post<ModelConfigView>('/model/reload');
}
