package main

import (
	"errors"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
)

// TestCollectMastersConcurrent 钉住 ADR-072：ForEachMaster 的回调是**并发**进入的
// （每个主节点一个 goroutine），收集必须加锁。
//
// 不加锁时 append 会丢元素：3 分片真集群上实测约 8% 的调用只拿到 2 个主节点，
// db.scan 因此少扫一个分片并提前 done:true——静默漏数据。
// 这里用 8 个并发回调 × 200 轮逼近该竞态：丢元素在锁缺失时几乎必然出现，
// 加锁后恒为 8 且按地址有序。`go test -race` 下同样必须干净。
func TestCollectMastersConcurrent(t *testing.T) {
	const n = 8
	// 客户端只建一次、每轮复用：这里要逼近的是 append 的并发，不是构造开销。
	// 地址一律用 IP 字面量——写主机名会触发一次 DNS 解析（Windows 上无对应记录时
	// 要等 2s 解析超时），把用例无谓地拖长。
	clients := make([]*redis.Client, n)
	for i := range clients {
		clients[i] = redis.NewClient(&redis.Options{Addr: "10.0.0." + string(rune('1'+i)) + ":6379"})
	}
	for round := 0; round < 200; round++ {
		got, err := collectMasters(func(fn func(*redis.Client) error) error {
			var wg sync.WaitGroup
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					if err := fn(clients[i]); err != nil {
						t.Error(err)
					}
				}(i)
			}
			wg.Wait()
			return nil
		})
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if len(got) != n {
			t.Fatalf("round %d: 收集到 %d 个主节点，应为 %d（并发 append 丢元素）", round, len(got), n)
		}
		for i := 1; i < len(got); i++ {
			if got[i-1].Options().Addr >= got[i].Options().Addr {
				t.Fatalf("round %d: 地址未按升序排列: %q >= %q", round, got[i-1].Options().Addr, got[i].Options().Addr)
			}
		}
	}
}

// TestCollectMastersPropagatesError 遍历本身失败时必须原样上抛（不返回半截列表）。
func TestCollectMastersPropagatesError(t *testing.T) {
	sentinel := errors.New("CLUSTER SLOTS failed")
	got, err := collectMasters(func(fn func(*redis.Client) error) error {
		_ = fn(redis.NewClient(&redis.Options{Addr: "10.0.0.1:6379"}))
		return sentinel
	})
	if !errors.Is(err, sentinel) || got != nil {
		t.Fatalf("err=%v got=%v，应原样上抛且不返回半截列表", err, got)
	}
}
