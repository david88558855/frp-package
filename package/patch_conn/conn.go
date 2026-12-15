// Copyright 2016 fatedier, fatedier@gmail.com
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package patch_conn

// patch 暴露统计流量hook，实现http长连接情况下，能够实时更新流量
// "github.com/david88558855/frp-package/pkg/util/net"

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	quic "github.com/apernet/quic-go"
	"github.com/fatedier/golib/crypto"

	"github.com/david88558855/frp-package/pkg/util/xlog"
)

type ContextGetter interface {
	Context() context.Context
}

type ContextSetter interface {
	WithContext(ctx context.Context)
}

func NewLogFromConn(conn net.Conn) *xlog.Logger {
	if c, ok := conn.(ContextGetter); ok {
		return xlog.FromContextSafe(c.Context())
	}
	return xlog.New()
}

func NewContextFromConn(conn net.Conn) context.Context {
	if c, ok := conn.(ContextGetter); ok {
		return c.Context()
	}
	return context.Background()
}

// ContextConn is the connection with context
type ContextConn struct {
	net.Conn

	ctx context.Context
}

func NewContextConn(ctx context.Context, c net.Conn) *ContextConn {
	return &ContextConn{
		Conn: c,
		ctx:  ctx,
	}
}

func (c *ContextConn) WithContext(ctx context.Context) {
	c.ctx = ctx
}

func (c *ContextConn) Context() context.Context {
	return c.ctx
}

type WrapReadWriteCloserConn struct {
	io.ReadWriteCloser

	underConn net.Conn

	remoteAddr net.Addr
}

func WrapReadWriteCloserToConn(rwc io.ReadWriteCloser, underConn net.Conn) *WrapReadWriteCloserConn {
	return &WrapReadWriteCloserConn{
		ReadWriteCloser: rwc,
		underConn:       underConn,
	}
}

func (conn *WrapReadWriteCloserConn) LocalAddr() net.Addr {
	if conn.underConn != nil {
		return conn.underConn.LocalAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *WrapReadWriteCloserConn) SetRemoteAddr(addr net.Addr) {
	conn.remoteAddr = addr
}

func (conn *WrapReadWriteCloserConn) RemoteAddr() net.Addr {
	if conn.remoteAddr != nil {
		return conn.remoteAddr
	}
	if conn.underConn != nil {
		return conn.underConn.RemoteAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *WrapReadWriteCloserConn) SetDeadline(t time.Time) error {
	if conn.underConn != nil {
		return conn.underConn.SetDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "wrap", Source: nil, Addr: nil, Err: errors.New("deadline not supported")}
}

func (conn *WrapReadWriteCloserConn) SetReadDeadline(t time.Time) error {
	if conn.underConn != nil {
		return conn.underConn.SetReadDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "wrap", Source: nil, Addr: nil, Err: errors.New("deadline not supported")}
}

func (conn *WrapReadWriteCloserConn) SetWriteDeadline(t time.Time) error {
	if conn.underConn != nil {
		return conn.underConn.SetWriteDeadline(t)
	}
	return &net.OpError{Op: "set", Net: "wrap", Source: nil, Addr: nil, Err: errors.New("deadline not supported")}
}

type CloseNotifyConn struct {
	net.Conn

	// 1 means closed
	closeFlag int32

	closeFn func()
}

// closeFn will be only called once
func WrapCloseNotifyConn(c net.Conn, closeFn func()) net.Conn {
	return &CloseNotifyConn{
		Conn:    c,
		closeFn: closeFn,
	}
}

func (cc *CloseNotifyConn) Close() (err error) {
	pflag := atomic.SwapInt32(&cc.closeFlag, 1)
	if pflag == 0 {
		// 必须关闭底层连接；调用 cc.Close() 会无限递归。
		err = cc.Conn.Close()
		if cc.closeFn != nil {
			cc.closeFn()
		}
	}
	return
}

// StatsConn 按固定间隔把增量流量上报给 statsFunc。
//
// Read 与 Write 会被两个 goroutine 并发调用（HTTP 反向代理下读写分离），
// 因此所有计数器都用原子类型，flush 里的「读取并清零」用锁保护，
// 避免并发上报时丢数或重复上报。
type StatsConn struct {
	net.Conn

	closed     atomic.Bool
	totalRead  atomic.Int64
	totalWrite atomic.Int64
	statsFunc  func(deltaRead, deltaWrite int64)
	closeFunc  func()

	interval time.Duration // hook 调用间隔

	mu         sync.Mutex
	lastTime   time.Time
	deltaRead  int64
	deltaWrite int64
}

func WrapStatsConn(conn net.Conn, statsFunc func(deltaRead, deltaWrite int64), closeFunc func(), interval time.Duration) *StatsConn {
	return &StatsConn{
		Conn:      conn,
		statsFunc: statsFunc,
		interval:  interval,
		lastTime:  time.Now(),
		closeFunc: closeFunc,
	}
}

// flush 按间隔触发 hook。force 为 true 时无视间隔立即上报剩余增量。
//
// 回调在释放锁之后调用：statsFunc 会写 metrics（内部还有自己的锁），
// 持锁调用会把 HTTP 读写关键路径串行化。
func (statsConn *StatsConn) flush(force bool) {
	statsFunc := statsConn.statsFunc
	if statsFunc == nil {
		return
	}

	statsConn.mu.Lock()
	now := time.Now()
	if !force && statsConn.interval > 0 && now.Sub(statsConn.lastTime) < statsConn.interval {
		statsConn.mu.Unlock()
		return
	}
	if statsConn.deltaRead == 0 && statsConn.deltaWrite == 0 {
		statsConn.mu.Unlock()
		return
	}

	deltaRead, deltaWrite := statsConn.deltaRead, statsConn.deltaWrite
	statsConn.deltaRead, statsConn.deltaWrite = 0, 0
	statsConn.lastTime = now
	statsConn.mu.Unlock()

	statsFunc(deltaRead, deltaWrite)
}

func (statsConn *StatsConn) Read(p []byte) (n int, err error) {
	n, err = statsConn.Conn.Read(p)
	if n > 0 {
		statsConn.totalRead.Add(int64(n))
		// closed 检查必须在锁内：否则与 Close 的 flush 竞争时，
		// 这段增量会在最后一次 flush 之后才写入，导致流量丢失。
		statsConn.mu.Lock()
		if !statsConn.closed.Load() {
			statsConn.deltaRead += int64(n)
		}
		statsConn.mu.Unlock()
		statsConn.flush(false)
	}
	return
}

func (statsConn *StatsConn) Write(p []byte) (n int, err error) {
	n, err = statsConn.Conn.Write(p)
	if n > 0 {
		statsConn.totalWrite.Add(int64(n))
		statsConn.mu.Lock()
		if !statsConn.closed.Load() {
			statsConn.deltaWrite += int64(n)
		}
		statsConn.mu.Unlock()
		statsConn.flush(false)
	}
	return
}

func (statsConn *StatsConn) Close() (err error) {
	statsConn.mu.Lock()
	if statsConn.closed.Load() {
		statsConn.mu.Unlock()
		return
	}
	statsConn.closed.Store(true)
	statsConn.mu.Unlock()

	err = statsConn.Conn.Close()
	// 连接已关闭，不会再有并发读写，此处强制上报剩余增量。
	statsConn.flush(true)
	if statsConn.closeFunc != nil {
		statsConn.closeFunc()
	}
	return
}

// TotalRead returns the total bytes read through this connection.
func (statsConn *StatsConn) TotalRead() int64 {
	return statsConn.totalRead.Load()
}

// TotalWrite returns the total bytes written through this connection.
func (statsConn *StatsConn) TotalWrite() int64 {
	return statsConn.totalWrite.Load()
}

type wrapQuicStream struct {
	*quic.Stream
	c *quic.Conn
}

func QuicStreamToNetConn(s *quic.Stream, c *quic.Conn) net.Conn {
	return &wrapQuicStream{
		Stream: s,
		c:      c,
	}
}

func (conn *wrapQuicStream) LocalAddr() net.Addr {
	if conn.c != nil {
		return conn.c.LocalAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *wrapQuicStream) RemoteAddr() net.Addr {
	if conn.c != nil {
		return conn.c.RemoteAddr()
	}
	return (*net.TCPAddr)(nil)
}

func (conn *wrapQuicStream) Close() error {
	conn.CancelRead(0)
	return conn.Stream.Close()
}

func NewCryptoReadWriter(rw io.ReadWriter, key []byte) (io.ReadWriter, error) {
	encReader := crypto.NewReader(rw, key)
	encWriter, err := crypto.NewWriter(rw, key)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Writer
	}{
		Reader: encReader,
		Writer: encWriter,
	}, nil
}
