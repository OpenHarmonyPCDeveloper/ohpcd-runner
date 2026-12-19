# 设计记录

[English](README.en.md) | [简体中文](README.md)

协议与 Runner 的几处取舍记在这里。每份记录写明背景、决定、考虑过的别的做法和影响。

| 编号 | 决定 | 日期 |
|---|---|---|
| ADR-001 | 基础设施错误不计入重试次数 | 2026-11-30 |
| ADR-002 | 新增 verifying 状态 | 2026-11-30 |
| ADR-003 | 认领时 worker 并发计数必须与任务认领同事务原子更新 | 2026-11-30 |
| ADR-004 | 隔离级别三级命名（strong 仅限内核级隔离） | 2026-12-01 |
| ADR-005 | run 编排：一个作业就是一条任务，作业结论写在结果文件里 | 2026-12-02 |
| ADR-006 | 工位组：组是工位在库里的属性，认领时由控制面按组过滤 | 2026-12-08 |
| ADR-007 | GitHub 任务来源：Runner 直接作为 GitHub 的自托管 runner 接入仓库 | 2026-12-13 |

阅读提示：

- 协议以 [`protocol/PROTOCOL.md`](../../protocol/PROTOCOL.md) 为准，另有英文版 [`protocol/PROTOCOL.en.md`](../../protocol/PROTOCOL.en.md)。
- 记录写的是作出决定时的情况。与当前的实现不一致时，以 [`protocol/PROTOCOL.md`](../../protocol/PROTOCOL.md) 和源码为准。

新的设计记录接着编号，放在本目录，文件名用「编号-短标题」。

每份记录在本目录里另有英文版，文件名在后面加 `.en.md`。
