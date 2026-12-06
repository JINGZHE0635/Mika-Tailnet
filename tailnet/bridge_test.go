package tailnet

import (
	"net"
	"testing"
	"time"
)

// TestBridge 验证 bridge() 的双向拷贝：一个回显服务 + 一条客户端连接，
// 数据能过去、能回来。这条路径是 tailnet 流 → Mika MiniHttpServer 的唯一通路，
// 错了就是「连上了但请求没反应」。
func TestBridge(t *testing.T) {
	srv, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go func() {
		for {
			c, err := srv.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 512)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						c.Write([]byte("echo:"))
						c.Write(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	localPort := srv.Addr().(*net.TCPAddr).Port

	// 模拟 tailnet 那一端：一条普通 TCP 连接走 bridge，应等价于直连回显服务。
	client, server := net.Pipe()
	go bridge(server, localPort)
	defer client.Close()

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	// 服务端分两次 Write（"echo:" 再负载），单次 ReadAtLeast 可能只拿到前半段，
	// 所以这里累积读到期望长度为止，否则测试会随机失败而代码其实是对的。
	want := "echo:hello"
	buf := make([]byte, 0, 64)
	tmp := make([]byte, 64)
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	for len(buf) < len(want) {
		n, err := client.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			t.Fatalf("read after %q: %v", buf, err)
		}
	}
	if got := string(buf[:len(want)]); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
