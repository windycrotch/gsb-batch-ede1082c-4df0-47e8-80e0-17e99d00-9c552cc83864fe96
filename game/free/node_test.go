package main

import (
	"fmt"
	"os"
	"testing"
	"time"

	"goplay/pb"

	console "github.com/AsynkronIT/goconsole"
	"github.com/AsynkronIT/protoactor-go/remote"
)

//集成测试,需要本地启动 remote 节点(127.0.0.1:8081),
//设置 GOPLAY_INTEGRATION=1 才会运行
func TestNode(t *testing.T) {
	if os.Getenv("GOPLAY_INTEGRATION") == "" {
		t.Skip("skipping integration test; set GOPLAY_INTEGRATION=1 to run")
	}
	remote.Start("127.0.0.1:0")
	activate("hello")
	<-time.After(time.Minute)
	activate("hello")
	console.ReadLine()
}

func activate(name string) {
	timeout := 1 * time.Second
	res, err := remote.SpawnNamed("127.0.0.1:8081", "remote1", name, timeout)
	if err != nil {
		fmt.Println(err)
		return
	}
	pid := res.GetPid()
	if pid == nil {
		fmt.Println("remote pid is nil")
		return
	}
	res1, _ := pid.RequestFuture(new(pb.Request), timeout).Result()
	fmt.Println("res ", res1)
	response := res1.(*pb.Response)
	fmt.Println(response)
	//pid.Stop()
	//
	//pid, _ = remote.SpawnNamed("127.0.0.1:8080", "remote2", name, timeout)
	res1, _ = pid.RequestFuture(new(pb.Request), timeout).Result()
	response = res1.(*pb.Response)
	fmt.Println(response)
}
