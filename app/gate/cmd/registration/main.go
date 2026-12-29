// Command registration checks the deployment portion of a gateway config offline.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/server"
	"google.golang.org/protobuf/encoding/protojson"
)

func check(args []string) error {
	if len(args) < 4 || args[2] == "" {
		return errors.New("用法: janus-registration 配置.json PodIP 集群ID etcd地址 [etcd地址...]")
	}
	dir, err := os.OpenRoot(filepath.Dir(args[0]))
	if err != nil {
		return errors.New("无法读取网关配置目录")
	}
	raw, err := dir.ReadFile(filepath.Base(args[0]))
	if closeErr := dir.Close(); err != nil || closeErr != nil {
		return errors.New("无法读取网关配置")
	}
	var bc conf.Bootstrap
	if err = protojson.Unmarshal(raw, &bc); err != nil {
		return errors.New("网关配置格式错误")
	}
	rc := &conf.Registry{Etcd: &conf.Etcd{Endpoints: args[3:]}}
	plan, err := server.NewDeployment(bc.Label, bc.Server, rc, args[1], args[2])
	if err != nil {
		return err
	}
	_, err = fmt.Printf("注册配置有效 · 节点 %s · 健康端点 %s · etcd 地址 %d 个 · 未联网\n", bc.Label.Node, plan.HealthAddress(), len(args)-3)
	return err
}

func main() {
	if err := check(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
