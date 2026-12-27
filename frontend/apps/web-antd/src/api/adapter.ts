import { requestClient } from '#/api/request';

export interface AdapterField {
  key: string;
  label: string;
  type: string; // text | secret | number | switch | select | textarea
  required?: boolean;
  default?: any;
  description?: string;
  placeholder?: string;
  options?: string[];
}

export interface AdapterSchema {
  adapter_fields?: AdapterField[];
  instance_fields: AdapterField[];
  instance_default?: Record<string, any>;
}

export interface AdapterInstanceInfo {
  name?: string;
  bot_id?: string;
  uin?: number;
  url?: string;
  online: boolean;
}

export interface AdapterDetail {
  name: string;
  version?: string;
  running: boolean;
  schema?: AdapterSchema;
  instances?: AdapterInstanceInfo[];
}

export function listAdaptersDetailed() {
  return requestClient.get<AdapterDetail[]>('/adapters/detailed');
}

export function getAdapterConfig(name: string) {
  return requestClient.get<Record<string, any>>(`/adapters/${name}/config`);
}

export function updateAdapterConfig(name: string, config: Record<string, any>) {
  return requestClient.post(`/adapters/${name}/config`, config);
}
