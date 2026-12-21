package ftp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PortPool allocates passive data ports within a configured [minPort, maxPort] range.
type PortPool struct {
	mu      sync.Mutex
	minPort int
	maxPort int
	next    int
	inUse   map[int]bool
}

func newPortPool(minPort, maxPort int) *PortPool {
	return &PortPool{
		minPort: minPort,
		maxPort: maxPort,
		next:    minPort,
		inUse:   make(map[int]bool),
	}
}

type passiveListener struct {
	ln      net.Listener
	port    int
	pool    *PortPool
	relOnce sync.Once
}

func (p *PortPool) Listen(bindIP string) (*passiveListener, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	span := p.maxPort - p.minPort + 1
	for range span {
		port := p.next
		p.next++
		if p.next > p.maxPort {
			p.next = p.minPort
		}
		if p.inUse[port] {
			continue
		}
		addr := net.JoinHostPort(bindIP, strconv.Itoa(port))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		p.inUse[port] = true
		return &passiveListener{
			ln:   ln,
			port: port,
			pool: p,
		}, nil
	}
	return nil, errors.New("no passive ports available")
}

func (pl *passiveListener) AcceptData(ctx context.Context, expectedPeerIP string, tlsCfg *tls.Config, idleTimeout time.Duration) (net.Conn, error) {
	defer pl.Close()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = pl.Close()
	})
	defer stopCancel()

	if tcpLn, ok := pl.ln.(*net.TCPListener); ok {
		_ = tcpLn.SetDeadline(time.Now().Add(15 * time.Second))
	}
	conn, err := pl.ln.Accept()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if expectedPeerIP != "" {
		remoteIP := extractIP(conn.RemoteAddr())
		if remoteIP != "" && remoteIP != expectedPeerIP && !(isLoopbackIP(remoteIP) && isLoopbackIP(expectedPeerIP)) {
			_ = conn.Close()
			return nil, fmt.Errorf("passive data peer IP %s does not match control IP %s", remoteIP, expectedPeerIP)
		}
	}
	if tlsCfg != nil {
		tc := tls.Server(conn, tlsCfg)
		_ = tc.SetDeadline(time.Now().Add(15 * time.Second))
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("data TLS handshake: %w", err)
		}
		_ = tc.SetDeadline(time.Time{})
		return wrapIdleDeadlineConn(tc, idleTimeout), nil
	}
	return wrapIdleDeadlineConn(conn, idleTimeout), nil
}

type idleDeadlineConn struct {
	net.Conn
	idle time.Duration
}

func wrapIdleDeadlineConn(c net.Conn, idle time.Duration) net.Conn {
	if idle <= 0 {
		return c
	}
	return &idleDeadlineConn{Conn: c, idle: idle}
}

func (ic *idleDeadlineConn) Read(p []byte) (int, error) {
	_ = ic.Conn.SetReadDeadline(time.Now().Add(ic.idle))
	return ic.Conn.Read(p)
}

func (ic *idleDeadlineConn) Write(p []byte) (int, error) {
	_ = ic.Conn.SetWriteDeadline(time.Now().Add(ic.idle))
	return ic.Conn.Write(p)
}

func (pl *passiveListener) Close() error {
	var err error
	pl.relOnce.Do(func() {
		if pl.ln != nil {
			err = pl.ln.Close()
		}
		if pl.pool != nil {
			pl.pool.mu.Lock()
			delete(pl.pool.inUse, pl.port)
			pl.pool.mu.Unlock()
		}
	})
	return err
}

func parsePORTArg(arg string) (string, int, error) {
	parts := strings.Split(strings.TrimSpace(arg), ",")
	if len(parts) != 6 {
		return "", 0, fmt.Errorf("invalid PORT format")
	}
	nums := make([]int, 6)
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || v < 0 || v > 255 {
			return "", 0, fmt.Errorf("invalid PORT byte %q", p)
		}
		nums[i] = v
	}
	ip := fmt.Sprintf("%d.%d.%d.%d", nums[0], nums[1], nums[2], nums[3])
	port := nums[4]*256 + nums[5]
	if port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid PORT number %d", port)
	}
	return ip, port, nil
}

func formatPASVAddr(ipStr string, port int) (string, error) {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		ip = net.IPv4(127, 0, 0, 1)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return "", fmt.Errorf("PASV requires IPv4 address (use EPSV for IPv6)")
	}
	p1 := port / 256
	p2 := port % 256
	return fmt.Sprintf("(%d,%d,%d,%d,%d,%d)", ip4[0], ip4[1], ip4[2], ip4[3], p1, p2), nil
}

func extractIP(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

func isLoopbackIP(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	return ip != nil && ip.IsLoopback()
}
