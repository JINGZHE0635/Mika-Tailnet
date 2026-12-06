// Package tailnet 把 tsnet 嵌进 Android 进程（用户态 netstack，不占 VpnService 槽位）。
//
// 设计要点（照着 Mika 的实际需要剪的）：
//   - Start 起一个 tsnet 节点，stateDir 存节点身份；authKey 为空则走交互式登录，
//     LoginURL 给出授权地址由人扫码/浏览器批准。
//   - Start 绝不等「登录完成」：只等到 Running 或确实需要人授权就返回。否则没 authKey 时
//     tsnet.Up 会一直阻塞到自己超时，交互式登录这条唯一无密钥的路径会被堵死
//     —— UI 拿不到 AuthURL，用户没有可点的链接。
//   - BridgeToLocal 把 tailnet 上的连接双向拷贝到本机 127.0.0.1:PORT，于是 Mika 现有的
//     MiniHttpServer 一行不用改：对 HTTP 层来说请求来自回环，天然通过地址白名单。
package tailnet

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

// Node 是一个嵌入式 tailnet 节点。
type Node struct {
	mu  sync.Mutex
	srv *tsnet.Server
	ln  net.Listener
}

// needLogin 表示节点在等人工授权，不是故障。
type needLogin struct{ url string }

func (e *needLogin) Error() string {
	if e.url == "" {
		return "tailnet: waiting for interactive login"
	}
	return "tailnet: waiting for login at " + e.url
}

// Start 起节点。stateDir 建议放 app 私有目录（filesDir/tailnet）。
// authKey 传空表示走交互式登录，此时 LoginURL() 会给出授权地址。
//
// 返回的 Node 不保证已经拿到 tailnet IP：没有 authKey 时要等人工授权完成。
// 调用方用 IP() 判断是否已连上（空串 = 等授权），用 LoginURL() 取授权链接。
func Start(stateDir, hostname, authKey string) (*Node, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	// Android App 沙箱里 tailscale 的 LogsDir() 找不到任何可写目录：GOOS=linux 下它会先试
	// /var/lib/tailscale（无权限）、再试 os.UserCacheDir()（App 没有 HOME/XDG_CACHE_HOME），
	// cwd 是 "/" 被跳过，最后 os.MkdirTemp("") 也失败 —— 于是直接 panic("no safe place
	// found to store log state")。那是 Go 的 panic，不是 error，Kotlin 侧 runCatching 接不住，
	// 整个进程会被 SIGABRT 杀掉（实测 emulator 上点开关即闪退）。
	// TS_LOGS_DIR 是它唯一认的环境变量开关，指向 App 私有目录即可；TMPDIR 一并改，
	// 免得别处再落到不可写的 /tmp。
	_ = os.MkdirAll(filepath.Join(stateDir, "logs"), 0o700)
	os.Setenv("TS_LOGS_DIR", filepath.Join(stateDir, "logs"))
	os.Setenv("TMPDIR", stateDir)

	srv := &tsnet.Server{
		Dir:      stateDir,
		Hostname: hostname,
		AuthKey:  authKey,
		// 用户态网络：不建 TUN、不碰 VpnService。
		UserLogf: func(format string, args ...any) { log.Printf("[tsnet] "+format, args...) },
	}
	if err := srv.Start(); err != nil {
		return nil, fmt.Errorf("tsnet start: %w", err)
	}
	n := &Node{srv: srv}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if _, err := n.awaitUp(ctx); err != nil {
		if _, ok := err.(*needLogin); !ok {
			// 真失败才关；等授权是正常状态，节点要留着等人点链接。
			_ = srv.Close()
			return nil, err
		}
	}
	return n, nil
}

// awaitUp 轮询本地状态：拿到 IP 返回地址；需要人登录返回 *needLogin。
func (n *Node) awaitUp(ctx context.Context) (string, error) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return "", fmt.Errorf("localclient: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("tailnet not up in time: %w", err)
		}
		st, err := lc.StatusWithoutPeers(ctx)
		if err == nil && st != nil {
			if st.BackendState == ipn.Running.String() && len(st.TailscaleIPs) > 0 {
				return st.TailscaleIPs[0].String(), nil
			}
			if st.BackendState == ipn.NeedsLogin.String() || st.BackendState == ipn.NeedsMachineAuth.String() {
				return "", &needLogin{url: st.AuthURL}
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("tailnet not up in time: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// LoginURL 返回交互式登录地址；已登录或还没生成链接时返回空串。
// 绝不阻塞在 Up() 上——那是原来登录路径彻底失效的原因。
func (n *Node) LoginURL() (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	srv := n.srv
	if srv == nil {
		return "", fmt.Errorf("tailnet node is stopped")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lc, err := srv.LocalClient()
	if err != nil {
		return "", err
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return "", err
	}
	if st == nil {
		return "", nil
	}
	if st.BackendState == ipn.Running.String() && len(st.TailscaleIPs) > 0 {
		return "", nil
	}
	return st.AuthURL, nil
}

// IP 返回本节点在 tailnet 上的地址（100.x 或 fd7a:115c 段的 IPv6）。
// 还没连上时返回空串、无错误——那只是「等授权」。
func (n *Node) IP() (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	srv := n.srv
	if srv == nil {
		return "", fmt.Errorf("tailnet node is stopped")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ip, err := n.awaitUp(ctx)
	if err != nil {
		if _, ok := err.(*needLogin); ok {
			return "", nil
		}
		return "", err
	}
	return ip, nil
}

// Status 一段人读的状态摘要。
func (n *Node) Status() (string, error) {
	ip, err := n.IP()
	if err != nil {
		return "", err
	}
	if ip == "" {
		return "tailnet up, waiting for login", nil
	}
	return "tailnet up, ip=" + ip, nil
}

// BridgeToLocal 在 tailnet 的 listenPort 上监听，把每条连接双向拷贝到
// 127.0.0.1:localPort。localhost 上跑的就是 Mika 自己的 MiniHttpServer。
//
// 这样做的原因：Mika 的 accept 回调会做 privateAddress(local) && privateAddress(remote)
// 判定，tailnet 流桥过来之后 remote 是 127.0.0.1，天然通过；不必改 HTTP 层。
// 代价是多一次内存拷贝，量级可忽略。
func (n *Node) BridgeToLocal(listenPort, localPort int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.srv == nil {
		return fmt.Errorf("tailnet node is stopped")
	}
	if n.ln != nil {
		_ = n.ln.Close()
		n.ln = nil
	}
	ln, err := n.srv.Listen("tcp", fmt.Sprintf(":%d", listenPort))
	if err != nil {
		return fmt.Errorf("tailnet listen :%d: %w", listenPort, err)
	}
	n.ln = ln
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go bridge(c, localPort)
		}
	}()
	return nil
}

func bridge(c net.Conn, localPort int) {
	defer c.Close()
	up, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", localPort), 5*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

// Stop 关闭监听与节点。
func (n *Node) Stop() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ln != nil {
		_ = n.ln.Close()
		n.ln = nil
	}
	if n.srv != nil {
		err := n.srv.Close()
		n.srv = nil
		return err
	}
	return nil
}

// DefaultStateDir 给 Kotlin 侧一个默认落点。
func DefaultStateDir(filesDir string) string { return filepath.Join(filesDir, "tailnet") }
