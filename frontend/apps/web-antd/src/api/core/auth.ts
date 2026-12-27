import { requestClient } from '#/api/request';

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
    user: { name: string };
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

  /** /auth/me 返回 */
  export interface MeResult {
    user: {
      name: string;
      group: string;
      bindings: Array<{
        adapter: string;
        userID: string;
        nickname?: string;
        boundAt: string;
      }>;
      createdAt: string;
      hasPassword: boolean;
    };
    perms: string[];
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

/** 注册（需要机器人签发的注册码） */
export async function registerApi(data: {
  code: string;
  password: string;
  username?: string;
}) {
  return requestClient.post<AuthApi.LoginResult>('/auth/register', data);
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
