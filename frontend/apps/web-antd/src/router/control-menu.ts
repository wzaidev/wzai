import type { AuthApi } from '#/api';

/**
 * Client-side control-plane menu nodes.
 *
 * The Go service only knows about the legacy system pages when it builds
 * /api/menu/all. The account / multi-agent control plane routes live in this
 * frontend; we merge them into the backend menu tree (accessMode=backend makes
 * that tree the only route source) and gate visibility using /api/auth/me
 * (`is_root`, `agents[].role`, perms).
 */
export interface ControlMenuNode {
  children?: ControlMenuNode[];
  component?: string;
  meta?: Record<string, any>;
  name: string;
  path: string;
  redirect?: string;
}

export function buildControlMenu(
  me: AuthApi.MeResult | null,
): ControlMenuNode | null {
  if (!me) return null;

  const perms = me.perms ?? me.permissions ?? [];
  const hasPerm = (code: string) =>
    perms.includes('*') || perms.includes(code);
  const isRoot = Boolean(me.is_root);
  const canManageUsers = isRoot || hasPerm('admin');
  const agents = me.agents ?? [];
  const canSeeAudit =
    isRoot ||
    agents.some((a) => a.role === 'owner' || a.role === 'admin');

  const children: ControlMenuNode[] = [
    {
      name: 'ControlAgents',
      path: '/control/agents',
      component: '/control/agents/index',
      meta: { icon: 'lucide:bot', title: 'Agent 管理' },
    },
    {
      name: 'ControlAgentDetail',
      path: '/control/agents/:id',
      component: '/control/agents/detail',
      meta: { hideInMenu: true, icon: 'lucide:bot', title: 'Agent 详情' },
    },
  ];

  if (
    isRoot ||
    hasPerm('ai') ||
    hasPerm('config') ||
    hasPerm('admin')
  ) {
    children.push({
      name: 'ControlModels',
      path: '/control/models',
      component: '/control/models/index',
      meta: { icon: 'lucide:sparkles', title: '模型与供应商' },
    });
  }

  if (canSeeAudit) {
    children.push({
      name: 'ControlAudit',
      path: '/control/audit',
      component: '/control/audit/index',
      meta: { icon: 'lucide:scroll-text', title: '审计日志' },
    });
  }
  if (canManageUsers) {
    children.push({
      name: 'ControlUsers',
      path: '/control/users',
      component: '/control/users/index',
      meta: { icon: 'lucide:users-round', title: '用户管理' },
    });
  }
  if (isRoot || hasPerm('plugins') || hasPerm('admin')) {
    children.push({
      name: 'ControlMarket',
      path: '/control/market',
      component: '/control/market/index',
      meta: { icon: 'lucide:store', title: '插件市场' },
    });
  }
  if (isRoot || hasPerm('plugins')) {
    children.push({
      name: 'ControlPlugins',
      path: '/control/plugins',
      component: '/control/plugins/index',
      meta: { icon: 'lucide:blocks', title: '外置插件权限' },
    });
  }
  if (isRoot) {
    children.push(
      {
        name: 'ControlRegistration',
        path: '/control/registration',
        component: '/control/registration/index',
        meta: { icon: 'lucide:user-plus', title: '注册与邀请' },
      },
      {
        name: 'ControlPolicies',
        path: '/control/policies',
        component: '/control/policies/index',
        meta: { icon: 'lucide:shield', title: '策略与配额' },
      },
    );
  }

  return {
    name: 'Control',
    path: '/control',
    redirect: '/control/agents',
    meta: { icon: 'lucide:bot', order: 4, title: 'Agent 控制面' },
    children,
  };
}
