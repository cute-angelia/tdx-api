package tdx

import (
	"context"
	"github.com/injoyai/ios"
	"github.com/injoyai/ios/module/tcp"
	"github.com/injoyai/logs"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"
)

var tdxDialer = &net.Dialer{
	Timeout:   4 * time.Second,
	KeepAlive: 20 * time.Second,
}

func normalizeTdxAddr(addr string) string {
	if !strings.Contains(addr, ":") {
		return addr + ":7709"
	}
	return addr
}

func NewTCPDial(addr string) ios.DialFunc {
	return tcp.NewDial(normalizeTdxAddr(addr))
}

func NewHostDial(hosts []string) ios.DialFunc {
	if len(hosts) == 0 {
		hosts = Hosts
	}
	var mu sync.Mutex
	index := 0

	return func(ctx context.Context) (ios.ReadWriteCloser, string, error) {
		mu.Lock()
		addr := hosts[index%len(hosts)]
		index++
		mu.Unlock()

		addr = normalizeTdxAddr(addr)
		c, err := tdxDialer.DialContext(ctx, "tcp", addr)
		return c, addr, err
	}
}

func NewRandomDial(hosts []string) ios.DialFunc {
	if len(hosts) == 0 {
		hosts = Hosts
	}
	return func(ctx context.Context) (ios.ReadWriteCloser, string, error) {
		addr := normalizeTdxAddr(hosts[rand.Intn(len(hosts))])
		c, err := tdxDialer.DialContext(ctx, "tcp", addr)
		return c, addr, err
	}
}

func NewRangeDial(hosts []string) ios.DialFunc {
	if len(hosts) == 0 {
		hosts = Hosts
	}
	return dialHostsInOrder(hosts, false)
}

// NewShuffledRangeDial 每次拨号随机打乱节点顺序后依次尝试，既把连接池分散到不同上游节点，又保留故障转移能力。
func NewShuffledRangeDial(hosts []string) ios.DialFunc {
	if len(hosts) == 0 {
		hosts = Hosts
	}
	return dialHostsInOrder(hosts, true)
}

func dialHostsInOrder(hosts []string, shuffle bool) ios.DialFunc {
	return func(ctx context.Context) (c ios.ReadWriteCloser, _ string, err error) {
		candidates := make([]string, len(hosts))
		copy(candidates, hosts)
		if shuffle && len(candidates) > 1 {
			rand.Shuffle(len(candidates), func(i, j int) {
				candidates[i], candidates[j] = candidates[j], candidates[i]
			})
		}
		for i, addr := range candidates {
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			default:
			}
			addr = normalizeTdxAddr(addr)
			c, err = tdxDialer.DialContext(ctx, "tcp", addr)
			if err == nil {
				return c, addr, nil
			}
			if i < len(candidates)-1 {
				logs.Err(err, "等待500ms后尝试下一个服务地址...")
				timer := time.NewTimer(500 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, "", ctx.Err()
				case <-timer.C:
				}
			}
		}
		return
	}
}
