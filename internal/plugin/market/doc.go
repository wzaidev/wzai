// Package market 是插件市场（Plugin Market）业务实现。
//
// 对应 Python 版 src/plugin_market/*：
//   - errors.py     -> errors.go     （MarketError / UpstreamError）
//   - catalog.py    -> catalog.go    （条目规范化、合并去重、筛选、统计排序、分页）
//   - cache.py      -> cache.go      （TTL 缓存 + 并发请求合并 + 磁盘 ETag 持久化）
//   - sources.py    -> sources.go    （信息源 / 下载源设置、条件请求、仓库索引抓取）
//   - releases.py   -> releases.go   （发布解析、下载校验、安装 / 卸载 / 更新检查）
//   - service.py    -> service.go    （Search / Get / Install / Uninstall / CheckUpdates / Feedback / Stats）
//   - documents.py  -> documents.go  （README / 更新日志读取、zip manifest 提取）
//   - engagement.py -> engagement.go （本地安装计数）
//   - feedback.py   -> feedback.go   （本地评分 / 评论存储与分页）
//
// 与 Python 版一致：网络错误直接暴露，不自动换源。
// 安装目录为 <root>/data/plugins（与 runtime 加载目录一致），市场自身数据位于
// <root>/data/plugins/market。
package market
