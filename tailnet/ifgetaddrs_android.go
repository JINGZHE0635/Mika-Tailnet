//go:build android && cgo

// Android 上 Go 的 net.Interfaces() 走 netlink route socket，SELinux 对普通 app UID 拒绝
// （tailscale#17311，netlinkrib: permission denied）。这里用 libc 的 getifaddrs(3) 兜底：
// 它和 java.net.NetworkInterface 走同一条被允许的路径，再通过 tailscale 公开的
// netmon.RegisterInterfaceGetter 注册进去。没有 fork 上游、没有自定义工具链。
package tailnet

/*
#include <ifaddrs.h>
#include <net/if.h>
#include <netinet/in.h>
#include <sys/ioctl.h>
#include <sys/socket.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
*/
import "C"

import (
	"fmt"
	"net"
	"net/netip"
	"unsafe"

	"tailscale.com/net/netmon"
)

func init() {
	netmon.RegisterInterfaceGetter(androidInterfaces)
}

const (
	flagUp           = 0x1
	flagLoopback     = 0x8
	flagRunning      = 0x40
	flagMulticast    = 0x1000
	flagBroadcast    = 0x2
	flagPointToPoint = 0x10
)

// androidInterfaces 用 getifaddrs 枚举网卡，按名字聚合成 netmon.Interface。
func androidInterfaces() ([]netmon.Interface, error) {
	var head *C.struct_ifaddrs
	if C.getifaddrs(&head) != 0 {
		return nil, errnoErr()
	}
	defer C.freeifaddrs(head)

	byName := map[string]*netmon.Interface{}
	var order []string
	for p := head; p != nil; p = p.ifa_next {
		if p.ifa_name == nil {
			continue
		}
		name := C.GoString(p.ifa_name)
		if name == "" {
			continue
		}
		if _, ok := byName[name]; !ok {
			ni := &net.Interface{
				Name:  name,
				Index: int(C.if_nametoindex(p.ifa_name)),
				MTU:   1500, // 用户态模式只把 MTU 当参考值，不再 ioctl 探测
				Flags: net.Flags(flagsOf(p.ifa_flags)),
			}
			byName[name] = &netmon.Interface{Interface: ni}
			order = append(order, name)
		}
		if p.ifa_addr == nil || p.ifa_netmask == nil {
			continue
		}
		iface := byName[name]
		switch p.ifa_addr.sa_family {
		case C.AF_INET:
			sa := (*C.struct_sockaddr_in)(unsafe.Pointer(p.ifa_addr))
			var b [4]byte
			copy(b[:], unsafe.Slice((*byte)(unsafe.Pointer(&sa.sin_addr)), 4))
			pfx := netip.PrefixFrom(netip.AddrFrom4(b), maskBits(unsafe.Pointer(p.ifa_netmask), 4))
			if pfx.IsValid() {
				iface.AltAddrs = append(iface.AltAddrs, addrOf(pfx))
			}
		case C.AF_INET6:
			sa := (*C.struct_sockaddr_in6)(unsafe.Pointer(p.ifa_addr))
			var b [16]byte
			copy(b[:], unsafe.Slice((*byte)(unsafe.Pointer(&sa.sin6_addr)), 16))
			pfx := netip.PrefixFrom(netip.AddrFrom16(b), maskBits(unsafe.Pointer(p.ifa_netmask), 16))
			if pfx.IsValid() {
				iface.AltAddrs = append(iface.AltAddrs, addrOf(pfx))
			}
		}
	}
	out := make([]netmon.Interface, 0, len(order))
	for _, n := range order {
		out = append(out, *byName[n])
	}
	return out, nil
}

func addrOf(p netip.Prefix) net.Addr {
	return &net.IPNet{IP: net.IP(p.Addr().AsSlice()), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}
}

func flagsOf(f C.uint) uint32 {
	var out uint32
	if f&C.IFF_UP != 0 {
		out |= flagUp
	}
	if f&C.IFF_LOOPBACK != 0 {
		out |= flagLoopback
	}
	if f&C.IFF_RUNNING != 0 {
		out |= flagRunning
	}
	if f&C.IFF_MULTICAST != 0 {
		out |= flagMulticast
	}
	if f&C.IFF_BROADCAST != 0 {
		out |= flagBroadcast
	}
	if f&C.IFF_POINTOPOINT != 0 {
		out |= flagPointToPoint
	}
	return out
}

func maskBits(mask unsafe.Pointer, width int) int {
	if width == 4 {
		m := (*C.struct_sockaddr_in)(mask)
		return countBits(unsafe.Slice((*byte)(unsafe.Pointer(&m.sin_addr)), 4))
	}
	m := (*C.struct_sockaddr_in6)(mask)
	return countBits(unsafe.Slice((*byte)(unsafe.Pointer(&m.sin6_addr)), 16))
}

func countBits(b []byte) int {
	n := 0
	for _, v := range b {
		for i := 7; i >= 0; i-- {
			if v&(1<<uint(i)) == 0 {
				return n
			}
			n++
		}
	}
	return n
}

func errnoErr() error { return fmt.Errorf("getifaddrs failed") }
