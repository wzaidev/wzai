// Package adaptericqq 的注册入口与「未编入」占位。
//
// ⚠️ **为什么整包默认不参与构建**：真实实现依赖私有模块 `lcgq`
// （`wzai/go.mod` 里用**绝对路径** replace 指向作者本机目录）。
// 那个目录在别的机器上不存在 ⇒ 只要包里有任何一个文件参与构建，
// `go build ./...` / `go vet ./...` 就整体失败 —— 门禁因此永远红，
// 而且换机器必然复现（HANDOVER「已知限制 1」）。
//
// 现在的口径：
//   - 默认（不带 tag）⇒ 真实实现**不编译**，框架照常构建/测试；
//   - 需要它时显式打开：`go build -tags icqq ./...`，
//     且必须先让 go.mod 的 replace 指向真实存在的 lcgq 检出；
//   - 本文件（无构建约束）负责在默认构建里**明确失败**：
//     配置里引用 icqq 时会得到「未编入本次构建 + 怎么打开」的可读错误，
//     而不是「未知适配器」这种误导性信息（静默缺失比缺功能更难排查）。
package adaptericqq

import (
	"errors"

	"github.com/wzai/wzai/core"
)

// AdapterName 是配置里引用这个适配器的名字（与 mioku-adapter-icqq 一致）。
const AdapterName = "icqq"

// CompileTag 是启用真实实现所需的构建标签。
const CompileTag = "icqq"

// ErrNotBuilt 表示 icqq 适配器没有编入本次构建。
var ErrNotBuilt = errors.New(
	"icqq 适配器未编入本次构建：用 `go build -tags " + CompileTag + "` 构建，" +
		"并把 wzai/go.mod 的 lcgq replace 指向真实存在的 lcgq-go 检出",
)

func init() {
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       AdapterName,
		Version:    "0.0.0-not-built",
		APIVersion: 1,
		Create: func(core.AdapterCreateContext) (core.Adapter, error) {
			return nil, ErrNotBuilt
		},
	})
}
