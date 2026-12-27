import dayjs from 'dayjs';

/** Placeholder returned by the backend for masked secrets. */
export const MASK = '********';

export const ROLE_OPTIONS = [
  { label: 'Owner（所有者）', value: 'owner' },
  { label: 'Admin（管理员）', value: 'admin' },
  { label: 'Viewer（只读）', value: 'viewer' },
];

/** Roles that can be assigned to an agent member (owner is transferred). */
export const MEMBER_ROLE_OPTIONS = [
  { label: 'Admin（管理员）', value: 'admin' },
  { label: 'Viewer（只读）', value: 'viewer' },
];

export function roleLabel(role?: string): string {
  switch (role) {
    case 'owner': {
      return 'Owner';
    }
    case 'admin': {
      return 'Admin';
    }
    case 'viewer': {
      return 'Viewer';
    }
    default: {
      return role || '无';
    }
  }
}

export function roleColor(role?: string): string {
  switch (role) {
    case 'owner': {
      return 'gold';
    }
    case 'admin': {
      return 'blue';
    }
    case 'viewer': {
      return 'default';
    }
    default: {
      return 'default';
    }
  }
}

export function formatTime(value?: null | string): string {
  if (!value) return '-';
  const d = dayjs(value);
  return d.isValid() ? d.format('YYYY-MM-DD HH:mm:ss') : String(value);
}

/** Parse a JSON object textarea; throws a user-facing Error when invalid. */
export function parseJsonObject(
  text: string,
  label = 'JSON',
): Record<string, any> {
  const raw = (text ?? '').trim();
  if (!raw) return {};
  let parsed: any;
  try {
    parsed = JSON.parse(raw);
  } catch (e: any) {
    throw new Error(`${label} 不是合法的 JSON：${e?.message ?? e}`);
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new Error(`${label} 必须是一个 JSON 对象（{ ... }）`);
  }
  return parsed as Record<string, any>;
}

/**
 * Top-level config diff for PATCH endpoints that merge maps:
 *  - new/changed keys are sent with the new value
 *  - removed keys are sent as null so the backend deletes them
 *  - unchanged keys (e.g. still-masked secrets "********") are omitted so the
 *    stored encrypted value is never overwritten with the mask placeholder.
 */
export function diffConfig(
  original: null | Record<string, any> | undefined,
  next: Record<string, any>,
): Record<string, any> {
  const orig = original ?? {};
  const patch: Record<string, any> = {};
  for (const key of Object.keys(next)) {
    if (
      !Object.prototype.hasOwnProperty.call(orig, key) ||
      JSON.stringify(orig[key]) !== JSON.stringify(next[key])
    ) {
      patch[key] = next[key];
    }
  }
  for (const key of Object.keys(orig)) {
    if (!Object.prototype.hasOwnProperty.call(next, key)) {
      patch[key] = null;
    }
  }
  return patch;
}

/** Copy text to clipboard with a legacy fallback. Resolves true on success. */
export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator?.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to legacy path
  }
  try {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}

/** Landing link for one-time tokens (IM one-click login / binding / invites). */
export function tokenLandingLink(token: string): string {
  const origin =
    typeof window === 'undefined' ? '' : window.location.origin;
  return `${origin}/#/auth/im?token=${encodeURIComponent(token)}`;
}

export function inviteRegisterLink(code: string): string {
  const origin =
    typeof window === 'undefined' ? '' : window.location.origin;
  return `${origin}/#/auth/register?invite=${encodeURIComponent(code)}`;
}

/** Pretty JSON for display, tolerant of strings / undefined. */
export function prettyJson(value: any): string {
  if (value === undefined || value === null) return '{}';
  if (typeof value === 'string') {
    try {
      return JSON.stringify(JSON.parse(value), null, 2);
    } catch {
      return value;
    }
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

export const GROUP_SETTING_KEYS_HINT =
  'personality / reply_style / reply_mode（字符串）；trigger_probability / reply_frequency（0~1 数字）；trigger_keywords / keywords（字符串数组）；enabled / group_memory / group_memory_enabled（布尔）；extra（对象）。未知键会被后端拒绝。';
