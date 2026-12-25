// internal/etcd/client.go
package etcd

import (
	"fmt"
	"go.etcd.io/etcd/client/v3"
	"login/internal/config"
	"shared/etcdwatch"
	"time"
)

func NewClient() (*clientv3.Client, error) {
	endpoints := config.AppConfig.Registry.Etcd.Hosts
	if len(endpoints) == 0 {
		endpoints = config.AppConfig.Etcd.Hosts
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("etcd endpoints are empty: configure Registry.Etcd.Hosts or Etcd.Hosts")
	}

	dialTimeout := config.AppConfig.Registry.Etcd.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = config.AppConfig.Timeouts.EtcdDialTimeout
	}
	if dialTimeout <= 0 {
		dialTimeout = 5 * time.Second
	}

	// WithFailover:半开连接、坏掉的成员、长时间停机后的重连都由它管(etcdwatch 包注释)。
	client, err := clientv3.New(etcdwatch.WithFailover(clientv3.Config{Endpoints: endpoints, DialTimeout: dialTimeout}))
	if err != nil {
		return nil, fmt.Errorf("failed to connect etcd endpoints %v: %w", endpoints, err)
	}
	return client, nil
}
