export const CLI_VERSION = '1.1.0'

export const PROVIDERS = {
  deepseek: {
    label: 'DeepSeek',
    providerName: 'DeepSeek',
    baseUrl: 'https://api.deepseek.com',
    model: 'deepseek-chat',
    authType: 'bearer',
    needsKey: true,
  },
  openai: {
    label: 'OpenAI',
    providerName: 'OpenAI',
    baseUrl: 'https://api.openai.com/v1',
    model: 'gpt-4o-mini',
    authType: 'bearer',
    needsKey: true,
  },
  openrouter: {
    label: 'OpenRouter',
    providerName: 'OpenRouter',
    baseUrl: 'https://openrouter.ai/api/v1',
    model: 'openai/gpt-4o-mini',
    authType: 'bearer',
    needsKey: true,
  },
  siliconflow: {
    label: 'SiliconFlow',
    providerName: 'SiliconFlow',
    baseUrl: 'https://api.siliconflow.cn/v1',
    model: 'deepseek-ai/DeepSeek-V3',
    authType: 'bearer',
    needsKey: true,
  },
  ollama: {
    label: 'Ollama（本地模型）',
    providerName: 'Ollama',
    baseUrl: 'http://127.0.0.1:11434/v1',
    model: 'qwen2.5:7b',
    authType: 'none',
    needsKey: false,
  },
  custom: {
    label: '自定义 OpenAI 兼容接口',
    providerName: 'Custom',
    baseUrl: '',
    model: '',
    authType: 'bearer',
    needsKey: true,
  },
}

export const DEFAULT_OWNER = '123456789'
export const DEFAULT_NICKNAME = '小助手'
export const DEFAULT_HUMAN_PORT = 8010
export const DEFAULT_BOT_PORT = 8080
export const META_FILE = '.wzai-meta.json'
export const DEPLOY_DIR = '.wzai'
export const PLACEHOLDER_API_KEY = 'your-api-key'
export const DEFAULT_ROOT_USER = 'root'
export const DEFAULT_SQLITE_PATH = 'data/wzai.db'
export const DEFAULT_DB_HOST = 'localhost'
export const DEFAULT_DB_PORT = 5432
export const DEFAULT_DB_USER = 'postgres'
export const DEFAULT_DB_NAME = 'wzai'
export const DEFAULT_DB_SSLMODE = 'disable'
export const DB_TYPES = ['sqlite', 'postgres']
