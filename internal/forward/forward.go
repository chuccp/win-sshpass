package forward

import (
	"fmt"
	"io"
	"net"
	"sync"
)

// Forwarder manages an active port-forwarding tunnel. It is returned by
// Client.LocalForward and Client.RemoteForward. The accept loop runs in a
// background goroutine; call Close to stop the tunnel and release resources.
type Forwarder struct {
	listener  net.Listener
	client    sshClientConn
	target    string // address to dial for each accepted connection
	direction string // "local" or "remote"
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
	handlers  sync.WaitGroup
	waitErr   error

	mu     sync.Mutex
	active map[net.Conn]struct{}
	closed bool
}

// sshClientConn is the subset of *ssh.Client used by Forwarder. It is
// extracted as an interface so forward.go does not need to import
// golang.org/x/crypto/ssh directly.
type sshClientConn interface {
	Dial(network, address string) (net.Conn, error)
	Listen(network, address string) (net.Listener, error)
}

// LocalForward creates a local port-forwarding tunnel. It listens on
// localAddr (e.g. "127.0.0.1:8080") and forwards each accepted connection to
// remoteAddr (e.g. "db.internal:3306") through the SSH connection.
//
// The returned Forwarder runs its accept loop in a background goroutine.
// Call Close to stop the tunnel.
func NewLocal(client sshClientConn, localAddr, remoteAddr string) (*Forwarder, error) {
	ln, err := net.Listen("tcp", localAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %w", localAddr, err)
	}
	f := &Forwarder{
		listener:  ln,
		client:    client,
		target:    remoteAddr,
		direction: "local",
		done:      make(chan struct{}),
	}
	go f.acceptLoop()
	return f, nil
}

// RemoteForward creates a remote port-forwarding tunnel. It asks the SSH
// server to listen on remoteAddr (e.g. "0.0.0.0:9090") and forwards each
// accepted connection to localAddr (e.g. "127.0.0.1:8080") on the local
// machine.
func NewRemote(client sshClientConn, remoteAddr, localAddr string) (*Forwarder, error) {
	ln, err := client.Listen("tcp", remoteAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on remote %s: %w", remoteAddr, err)
	}
	f := &Forwarder{
		listener:  ln,
		client:    client,
		target:    localAddr,
		direction: "remote",
		done:      make(chan struct{}),
	}
	go f.acceptLoop()
	return f, nil
}

// acceptLoop accepts connections in a loop until the listener is closed.
func (f *Forwarder) acceptLoop() {
	defer close(f.done)
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			f.mu.Lock()
			closed := f.closed
			if !closed {
				f.waitErr = err
			}
			f.mu.Unlock()
			if !closed {
				// An unexpected listener failure must not leave active
				// handlers (or Wait) blocked forever.
				_ = f.Close()
			}
			return
		}
		if !f.track(conn) {
			conn.Close()
			return
		}
		f.handlers.Add(1)
		go func() {
			defer f.handlers.Done()
			f.handle(conn)
		}()
	}
}

// handle forwards a single connection bidirectionally.
func (f *Forwarder) handle(conn net.Conn) {
	defer f.untrack(conn)
	defer conn.Close()

	var upstream net.Conn
	var err error
	type dialResult struct {
		conn net.Conn
		err  error
	}
	dialCh := make(chan dialResult, 1)
	go func() {
		var conn net.Conn
		var dialErr error
		if f.direction == "local" {
			// Local forward: dial the remote target through the SSH tunnel.
			conn, dialErr = f.client.Dial("tcp", f.target)
		} else {
			// Remote forward: dial the local target directly.
			conn, dialErr = net.Dial("tcp", f.target)
		}
		if conn != nil {
			f.mu.Lock()
			closed := f.closed
			f.mu.Unlock()
			if closed {
				_ = conn.Close()
				conn = nil
			}
		}
		dialCh <- dialResult{conn: conn, err: dialErr}
	}()
	select {
	case result := <-dialCh:
		upstream, err = result.conn, result.err
	case <-f.done:
		// Wait/Close must not remain blocked on a dial that never returns.
		go func() {
			result := <-dialCh
			if result.conn != nil {
				_ = result.conn.Close()
			}
		}()
		return
	}
	if err != nil {
		return
	}
	if !f.track(upstream) {
		_ = upstream.Close()
		return
	}
	defer f.untrack(upstream)
	defer upstream.Close()

	// Bidirectional copy. Propagate EOF with CloseWrite so a half-closed
	// request stream can still receive its response, then wait for the other
	// direction before closing both connections.
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(upstream, conn)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(conn, upstream)
		closeWrite(conn)
		done <- struct{}{}
	}()
	<-done
	<-done
}

type closeWriter interface {
	CloseWrite() error
}

func closeWrite(conn net.Conn) {
	if cw, ok := conn.(closeWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	// conns without half-close support are fully closed so the opposite copy
	// cannot remain blocked forever.
	_ = conn.Close()
}

func (f *Forwarder) track(conn net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	if f.active == nil {
		f.active = make(map[net.Conn]struct{})
	}
	f.active[conn] = struct{}{}
	return true
}

func (f *Forwarder) untrack(conn net.Conn) {
	f.mu.Lock()
	delete(f.active, conn)
	f.mu.Unlock()
}

// Close stops the forwarding tunnel and releases the listener. It is safe to
// call multiple times.
func (f *Forwarder) Close() error {
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		connections := make([]net.Conn, 0, len(f.active))
		for conn := range f.active {
			connections = append(connections, conn)
		}
		f.mu.Unlock()
		f.closeErr = f.listener.Close()
		for _, conn := range connections {
			conn.Close()
		}
	})
	return f.closeErr
}

// Wait blocks until the forwarding tunnel is closed (by Close or a listener
// error).
func (f *Forwarder) Wait() error {
	<-f.done
	f.handlers.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waitErr
}
