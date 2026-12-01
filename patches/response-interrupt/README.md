# response.interrupt

状态为 `keep`。当前基线由根 `manifest.json` 固定。本组独立应用。

为 new-api 的持久 Responses WebSocket 连接保留 `response.interrupt` 控制事件，
中断后按已交付输出结算并继续接收下一请求。结算时排队的中断沿用原上游连接。
最近一轮发布终态后、接纳下一条 `response.create` 前，原连接仍可转发指向该响应的中断。
上游决定接受或拒绝。匹配已发中断的 `response.interrupt.accepted` 或
`response.interrupt.failed` 在空闲或下一轮也会原样透传一次。中断和回执保留原字节及帧类型，
每轮终态和结算各处理一次。旧响应的增量、用量、终态和旧控制错误继续按历史关联 ID 过滤。

来源是 Ricky-Hao/new-api 的 `16c04caa5b0d8a0f748a247a947d1c6fef68e0ce`
相对初次提取基线 `f3d8b737b64842df0365c2a6696c276fbc409193` 的净差异。
同步上游时保留补丁的历史过滤和控制跟踪，同时沿用上游的请求插件回调、
终态处理及取消路径。`changes.patch` 保存当前基线到本组的 Git 净差异。

用根 `tools/prepare.sh` 准备正式生成 checkout 后，从维护根执行：

```sh
GOWORK=off GOFLAGS=-timeout=20m python3 tools/patchset.py test --target .work/application
```

定向回归覆盖终态发布后的中断、结算中排队的中断，以及空闲或下一轮收到的迟到回执。
完整 Go CI 继续执行应用的 `make test`。本组修改须保留结算和历史隔离合同，
并遵守生成应用 `AGENTS.md`、`.agents/rules/billing.md`。
更新和回写按根 `MAINTENANCE.md` 操作；上游只有在所选固定 base 已包含等价实现及
相应回归后才能替代本组。记录替代提交、行为证据并运行真实回归后才退役载荷。
