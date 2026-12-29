<div align="center">

<a href="https://openmeter.io">
  <img src="assets/logo.png" width="100" alt="OpenMeter 标志" />
</a>

# OpenMeter

**计量用量。管控访问。向客户收费。技术栈归你所有。**

OpenMeter 是为 AI、API 和按量计费产品打造的开源变现基础设施。它把高并发事件转化为实时用量，支撑访问管控，并处理按量计费——从定价、订阅到额度（credits）和发票。

它 API 优先、可组合，可以包办从原始用量到发票的整条链路，也可以只补齐你技术栈缺失的那部分，并与你现有的支付和税务服务商配合工作。

[快速开始](#快速开始) ·
[文档](https://openmeter.io/docs) ·
[已知问题](KNOWN-ISSUES.md) ·
[API 参考](https://openmeter.io/docs/api/open-source) ·
[社区](https://github.com/openmeterio/openmeter/discussions)

[![GitHub Release](https://img.shields.io/github/v/release/openmeterio/openmeter?style=flat-square)](https://github.com/openmeterio/openmeter/releases/latest)
[![CI Status](https://img.shields.io/github/actions/workflow/status/openmeterio/openmeter/ci.yaml?style=flat-square)](https://github.com/openmeterio/openmeter/actions/workflows/ci.yaml)
[![License](https://img.shields.io/github/license/openmeterio/openmeter?style=flat-square)](LICENSE)

</div>

## 各部分如何配合

![用量事件流经 OpenMeter 的计量器，进入查询、访问决策和计费](assets/how-openmeter-works.svg)

## OpenMeter 适合你吗？

| 问题 | 回答 |
| --- | --- |
| **它最适合什么？** | 采用按量或混合定价、预付额度，或需要一个统一数据源来管控用量上限的产品。 |
| **它不是什么？** | 不是打包的运营后台、支付处理商、税务引擎，也不是通用会计系统。如果你只需要固定价格的周期性订阅，直接对接支付服务商通常更简单。 |
| **成熟度如何？** | 发布版本为 beta，可能包含破坏性变更。[OpenMeter 计量引擎](https://openmeter.io/)已在生产环境运行多年，处理过数十亿用量事件。升级时请查看[发布说明](https://github.com/openmeterio/openmeter/releases)和[迁移指南](docs/migration-guides)。 |

## OpenMeter 提供什么

| 能力 | 涵盖内容 |
| --- | --- |
| **[计量用量](https://openmeter.io/docs/metering/overview)** | 摄入 CloudEvents，把用量归属到客户，实时聚合，并按时间窗口或维度查询。 |
| **[建模产品与定价](https://openmeter.io/docs/product-catalog/overview)** | 定义带版本的产品计划、功能、附加项，以及固定、周期、按单位、阶梯、套餐或动态价格；再为客户分配订阅。 |
| **[管控访问](https://openmeter.io/docs/billing/entitlements/overview)** | 计算功能访问权限和用量上限余额，供你的应用执行管控，支持向现有计量型权益（entitlement）一次性或按计划发放额度（grant）。 |
| **[按量收费](https://openmeter.io/docs/billing/overview)** | 对固定与按量费用计价，管理客户额度余额和订阅变更，并运行发票生命周期。 |
| **[集成](https://openmeter.io/docs/api/open-source)** | 使用开源 REST API 和 JavaScript、Python、Go SDK，发送 webhook，并对接外部开票服务商。 |

## 快速开始

本地评估环境需要 [Git](https://git-scm.com/) 和
[Docker with Compose](https://docs.docker.com/compose/)。下面的例子用 `curl`、Node.js
22+ 或 Python 3.9+ 均可。

```sh
git clone https://github.com/openmeterio/openmeter.git
cd openmeter/quickstart
docker compose up -d --wait
```

该环境内置一个 `api_requests_total` 计量器。下面任选一个客户端；每个例子都会发送一条 `request` 事件，并查询其计量值。

<details open>
<summary><strong>Bash (curl)</strong></summary>

```sh
curl -sS -o /dev/null -w '%{http_code}\n' \
  -X POST http://localhost:48888/api/v1/events \
  -H 'Content-Type: application/cloudevents+json' \
  --data-raw '{
    "specversion": "1.0",
    "type": "request",
    "id": "readme-curl-1",
    "source": "readme",
    "subject": "readme-curl",
    "data": { "method": "GET", "route": "/hello" }
  }'

response=
for attempt in 1 2 3 4 5 6 7 8 9 10; do
  response=$(curl -fsS 'http://localhost:48888/api/v1/meters/api_requests_total/query?subject=readme-curl')
  printf '%s' "$response" | grep -q '"value":1' && break
  sleep 1
done
printf '%s\n' "$response"
```

</details>

<details>
<summary><strong>TypeScript SDK</strong></summary>

安装 [OpenMeter TypeScript SDK](https://www.npmjs.com/package/@openmeter/sdk)：

```sh
npm install @openmeter/sdk tsx
```

保存为 `quickstart.ts`，然后运行 `npx tsx quickstart.ts`：

```ts
import { OpenMeter } from '@openmeter/sdk'

const openmeter = new OpenMeter({ baseUrl: 'http://localhost:48888' })

const queryUsage = () =>
  openmeter.meters.query('api_requests_total', {
    subject: ['readme-typescript'],
  })

async function main() {
  await openmeter.events.ingest({
    type: 'request',
    id: 'readme-typescript-1',
    source: 'readme',
    subject: 'readme-typescript',
    data: { method: 'GET', route: '/hello' },
  })

  let usage = await queryUsage()
  for (let attempt = 1; usage.data[0]?.value !== 1 && attempt < 10; attempt++) {
    await new Promise((resolve) => setTimeout(resolve, 1000))
    usage = await queryUsage()
  }

  if (usage.data[0]?.value !== 1) {
    throw new Error('usage was not processed in time')
  }
  console.log(usage.data[0].value)
}

main().catch((error) => {
  console.error(error)
  process.exitCode = 1
})
```

</details>

<details>
<summary><strong>Python SDK</strong></summary>

Python SDK 处于预览阶段，安装时需要启用预发布版本：

```sh
python -m pip install --pre openmeter
```

保存为 `quickstart.py`，然后运行 `python quickstart.py`：

```python
import time

from openmeter import Client
from openmeter.models import Event

with Client(endpoint="http://localhost:48888") as openmeter:
    openmeter.events.ingest_event(
        Event(
            id="readme-python-1",
            source="readme",
            specversion="1.0",
            type="request",
            subject="readme-python",
            data={"method": "GET", "route": "/hello"},
        )
    )

    for _ in range(10):
        usage = openmeter.meters.query_json(
            "api_requests_total",
            subject=["readme-python"],
        )
        if usage.data and usage.data[0].value == 1:
            break
        time.sleep(1)
    else:
        raise RuntimeError("usage was not processed in time")

    print(usage.data[0].value)
```

</details>

事件处理是异步的。例子成功结束时，计量值为 `1`。

> [!NOTE]
> 这套 Compose 环境是本地评估栈。它用 `latest` 版 OpenMeter 镜像同时运行 OpenMeter API、worker，以及 Kafka、ClickHouse、PostgreSQL、Redis 和 Svix；这不是生产拓扑。

接下来可以看[完整的开源快速开始](quickstart/README.md)，试试[计量示例](https://openmeter.io/docs/metering/guides/common-examples)，
加上[权益与用量上限](https://openmeter.io/docs/billing/entitlements/quickstart)，
或建模[产品计划与订阅](https://openmeter.io/docs/product-catalog/overview)。

用完后，删除容器及其本地数据卷：

```sh
docker compose down -v
```

## 运行 OpenMeter

核心运行时是 OpenMeter 的 API 与 worker 进程，加上 Kafka、
ClickHouse 和 PostgreSQL。Redis 是可选的，用于分布式去重和
查询进度；启用 webhook 投递时需要 Svix。[架构指南](https://openmeter.io/docs/open-source/architecture)
解释了完整的运行时与数据流。

官方的 [Kubernetes Helm chart](https://openmeter.io/docs/open-source/kubernetes)
面向开发部署，不适用于生产环境。

## 项目与社区

| 需求 | 前往 |
| --- | --- |
| 提问或讨论方案 | [GitHub Discussions](https://github.com/openmeterio/openmeter/discussions) |
| 报告可复现的 bug 或请求功能 | [GitHub Issues](https://github.com/openmeterio/openmeter/issues) |
| 跟踪变更 | [发布说明](https://github.com/openmeterio/openmeter/releases)与[迁移指南](docs/migration-guides) |
| 报告安全漏洞 | [安全政策](SECURITY.md) |
| 构建或贡献 | [贡献指南](CONTRIBUTING.md)与[行为准则](CODE_OF_CONDUCT.md) |

## 许可证

OpenMeter 采用 [Apache License 2.0](LICENSE) 授权。
