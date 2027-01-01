package wzai

// ToolLoopGiveUpNotice 在工具循环守卫判定重复卡死后注入，要求模型不要
// 再调用任何工具、只用已有信息给出最终结论（AmritaCore give-up prompt 思路）。
const ToolLoopGiveUpNotice = "[系统提示] 你已连续多次重复调用同一个工具且没有进展，任务已中止。不要再调用任何工具；任何额外的工具调用都会被拒绝。请只用已有信息直接向用户给出最终结论，并说明仍缺少什么。"
