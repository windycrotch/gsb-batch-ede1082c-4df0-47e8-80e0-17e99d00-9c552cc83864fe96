# free

* 百人场

## Installation

```
go build
```

## Usage:

```
./free-bin -node=1 -log_dir=./logs

./ctrl start free
./ctrl stop free
```

## TODO:
* 玩家离线时通过hall获取gate节点更新数据

## Test:

GOPATH 模式下运行(仓库位于 $GOPATH/src/goplay):

```
GO111MODULE=off go test goplay/game/free
```

覆盖内容:
* 结算一致性:牌桌金币变化 == 结算广播 == 货币变更同步(固定牌型与随机牌局)
* 庄家携带不足:按比例分配赔付,剩余下注本金退回
* 下注阶段离桌:下注/上庄/座位清理退款,重复离桌与再进入无残留
* 停服关桌:未结算下注退回,全员离桌通知,计时器停止,重复关桌幂等
* 牌型与倍数计算回归

集成测试 TestNode 默认跳过,需本地启动 remote 节点并设置
GOPLAY_INTEGRATION=1 才会运行。

