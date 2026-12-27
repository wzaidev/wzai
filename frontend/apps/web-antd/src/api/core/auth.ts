import { guestRequestClient, requestClient } from '#/api/request';

export namespace AuthApi {
  /** 登录接口参数 — username+password OR robot-issued token */
  export interface LoginParams {
    username?: string;
    password?: string;
    token?: string;
  }

  /** 后端返回的 session */
  export interface LoginResult {
    token: string;
    expiresAt: string;
    ttl: number;
    rotating: boolean;
    user: { name: string; id?: number };
    perms: string[];
  }

  export interface RefreshTokenResult {
    data: string;
    status: number;
  }

  /** /auth/status: 是否首次使用，需 root 设置密码 */
  export interface AuthStatus {
    enabled: boolean;
    rootNeedsPassword?: boolean;
  }

  /** Agent membership summary embedded in /auth/me */
  export interface MeAgent {
    id: number;
    name?: string;
    description?: string;
    owner_user_id?: number;
    role: 'admin' | 'owner' | 'viewer' | string;
    config?: Record<string, any>;
    created_at?: string;
    updated_at?: string;
  }

  /** IM identity binding summary (DB mode) */
  export interface MeIMIdentity {
    id?: number;
    user_id?: number;
    platform: string;
    im_user_id: string;
    nickname?: string;
    verified?: boolean;
    bound_at?: string;
  }

  /** /auth/me 返回 */
  export interface MeResult {
    /** DB account id (DB mode only) */
    id?: number;
    /** True for the root account (DB mode) */
    is_root?: boolean;
    /** Agents the caller owns or belongs to */
    agents?: MeAgent[];
    /** IM identities bound to the caller */
    im_identities?: MeIMIdentity[];
    user: {
      id?: number;
      name: string;
      display_name?: string;
      group: string;
      status?: string;
      disabled?: boolean;
      is_root?: boolean;
      bindings?: Array<{
        adapter: string;
        userID: string;
        nickname?: string;
        boundAt: string;
      }>;
      createdAt?: string;
      hasPassword?: boolean;
    };
    perms: string[];
    permissions?: string[];
  }

  /** 注册参数：bot 注册码 / 邀请码 / 开放注册 / IM 自动注册 */
  export interface RegisterParams {
    code?: string;
    invite_code?: string;
    username?: string;
    password?: string;
    platform?: string;
    im_user_id?: string;
    nickname?: string;
    im_auto?: boolean;
  }

  /** 注册成功但需要管理员审批（pending）时的返回 */
  export interface RegisterPendingResult {
    status: string;
    user?: { id?: number; name?: string; status?: string };
  }

  export type RegisterResult =
    | (LoginResult & {
        purpose?: string;
        guidance?: Record<string, any>;
      })
    | RegisterPendingResult;

  /** POST /auth/im-token/redeem 的返回（按 purpose 区分） */
  export interface ImRedeemResult {
    purpose?: string;
    /** im_login: 与登录接口一致的 session 字段 */
    token?: string;
    expiresAt?: string;
    ttl?: number;
    rotating?: boolean;
    user?: { name?: string; id?: number };
    perms?: string[];
    guidance?: Record<string, any>;
    /** link_identity */
    identity?: Record<string, any>;
    /** agent_invite */
    member?: { agent_id?: number; user_id?: number; role?: string };
    /** group_admin / reveal_secret */
    scope?: {
      agent_id?: number;
      platform?: string;
      group_id?: string;
    };
    payload?: Record<string, any>;
  }
}

/** 用户名+密码 登录 */
export async function loginApi(data: AuthApi.LoginParams) {
  return requestClient.post<AuthApi.LoginResult>('/auth/login', data);
}

/** token 登录（机器人签发的 5 分钟短码） */
export async function loginWithTokenApi(token: string) {
  return requestClient.post<AuthApi.LoginResult>('/auth/login', { token });
}

/** 注册（bot 注册码 / 邀请码 / 开放注册 / IM 自动注册） */
export async function registerApi(data: AuthApi.RegisterParams) {
  return requestClient.post<AuthApi.RegisterResult>('/auth/register', data);
}

/**
 * 兑换 IM 一次性令牌（登录 / 绑定身份 / 接受 Agent 邀请 / 群管理员 / 揭示）。
 * Uses the guest client so a 401 ("login required for this purpose") does not
 * trigger the global logout redirect; the landing page handles it.
 */
export async function imTokenRedeemApi(token: string) {
  return guestRequestClient.post<AuthApi.ImRedeemResult>(
    '/auth/im-token/redeem',
    { token },
  );
}

/** 首次启用时初始化 root 密码 */
export async function setupRootApi(password: string) {
  return requestClient.post<AuthApi.LoginResult>('/auth/setup-root', {
    password,
  });
}

/** auth 服务状态 */
export async function authStatusApi() {
  return requestClient.get<AuthApi.AuthStatus>('/auth/status');
}

/** 当前用户 + 权限 */
export async function meApi() {
  return requestClient.get<AuthApi.MeResult>('/auth/me');
}

/** 刷新（短 token 模式下为换发） */
export async function refreshTokenApi() {
  return requestClient.post<AuthApi.LoginResult>('/auth/refresh');
}

/** 退出 */
export async function logoutApi() {
  return requestClient.post('/auth/logout');
}

/** 权限码（vben frontend 依赖） */
export async function getAccessCodesApi() {
  const me = await meApi();
  return me.perms ?? [];
}
