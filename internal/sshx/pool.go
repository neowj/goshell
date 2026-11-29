package sshx

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// probeTimeout 是复用已有连接前做一次探活的上限。
//
// 为什么必须有上限：连接半死（对端断电、NAT 会话被静默丢弃、笔记本合盖一夜）
// 时 SendRequest 会永久阻塞，因为它等的是一个永远不会到来的回包。
// 没有上限的话，调用方（建会话、克隆会话）会一起被挂住。
//
// 为什么是 1.5 秒而不是更短：探活的结论有两个后果——判定为坏会把这条连接
// 从复用池里摘掉，让下一次连接重新认证。跨国链路、4G、跳板机前段的 sshd
// 在负载高时，单次往返 1 秒以上很常见；预算给到 1.5 秒再叠一次重试（见
// probeAlive），既能挡住僵尸连接，又不会把"慢"误判成"死"。
const probeTimeout = 1500 * time.Millisecond

// Pool 按 user@host:port 复用 SSH 连接。
//
// 为什么需要它：SSH 的一条 TCP 连接可以并行开多个 session（channel），
// 认证只做一次。终端里"克隆会话"和"多格布局"都会同时连同一台机器，
// 如果每次重建连接，用户就要反复输密码——这是体验灾难，也是资源浪费。
type Pool struct {
	mu sync.Mutex
	// conns 是"当前可复用"的那一条，每个 key 至多一条。
	//
	// 注意它不等于"所有活着的连接"：探活失败的连接会被摘出 conns 但
	// 继续为它上面的会话服务，直到那些会话自己结束（见 evict）。
	conns map[string]*pooledConn
	// live 是全部存活连接的台账，连接的生命周期由引用计数在这里结算。
	// 拆成两张表是这次修复的关键：以前 release 只会去 conns 里找，
	// 连接一旦被 drop，再归还引用就是空操作，引用计数从此不可信。
	live map[*ssh.Client]*pooledConn

	// inflight 是在途的握手。并发打开同一台主机时只让第一个请求真的拨号，
	// 其余等它的结果。没有这一层，点一下"连接"、再点几下标签，就会
	// 并发发起多次完整握手，既慢又可能互相踩（后到的连接把先到的顶掉）。
	inflight map[string]*dialCall

	// health 在连接健康度发生变化时被调用（不稳定 / 恢复 / 判定死亡）。
	// 上层据此告诉用户"不是终端坏了，是链路在抖"。
	health atomic.Pointer[func(key, state string)]
}

type pooledConn struct {
	client *ssh.Client
	key    string
	refs   int

	// gone 在**链路异常断开**时关闭。
	//
	// 注意它与"连接被关闭"不是一回事：会话正常结束时引用归零，我们也会
	// 主动 close 这条连接，那时 gone 不该关闭。只有对端 reset、网络中断、
	// 心跳超时这类"不是我们干的"才算掉线——上层据此决定要不要自动重连。
	gone     chan struct{}
	goneOnce sync.Once

	// byUs 记录这条连接是不是我们自己关的。
	// x/crypto 在 Close() 之后让 Wait() 返回 errConnectionClosed，
	// 所以"Wait 返回错误"无法区分主动关闭和掉线，只能自己记账。
	byUs atomic.Bool

	// stop 在连接被收尾时关闭，让心跳 goroutine 立刻退出，
	// 不必等下一个 ticker（最长 15 秒）才发现自己已经没活干。
	stop     chan struct{}
	stopOnce sync.Once

	// pingMu 保证同一条连接同时只有一个全局请求在飞。
	//
	// x/crypto 的 mux 对"要回包的全局请求"是持锁等待的：
	// 一个 keepalive 在等回包期间，任何第二个 SendRequest 都会阻塞在
	// 那把锁上。以前没有这层互斥，探活请求撞上心跳时会在自己的超时
	// 预算里失败，然后**把一条健康的连接关掉**。
	pingMu sync.Mutex
}

// markGone 幂等地把连接标记为"异常断开"。
func (e *pooledConn) markGone() {
	e.goneOnce.Do(func() { close(e.gone) })
}

// stopKeepAlive 让心跳 goroutine 立刻退出。
func (e *pooledConn) stopKeepAlive() {
	if e.stop == nil {
		return
	}
	e.stopOnce.Do(func() { close(e.stop) })
}

// connHandle 是一次 acquire 的结果，把引用计数所需的 key 与生命周期信号
// 一起交给调用方，避免在 Dial 里散着传五个返回值。
type connHandle struct {
	client *ssh.Client
	key    string
	gone   <-chan struct{}
	reused bool
}

// dialCall 表示一次在途握手，done 关闭前所有等待者阻塞在它上面。
type dialCall struct {
	done chan struct{}
	err  error
}

// NewPool 创建空连接池。
func NewPool() *Pool {
	return &Pool{
		conns:    map[string]*pooledConn{},
		live:     map[*ssh.Client]*pooledConn{},
		inflight: map[string]*dialCall{},
	}
}

// SetHealthHook 注册连接健康度回调。回调会在心跳 goroutine 里被调用，
// 实现必须快速返回（只做投递，不做 I/O）。
func (p *Pool) SetHealthHook(fn func(key, state string)) {
	if fn == nil {
		p.health.Store(nil)
		return
	}
	p.health.Store(&fn)
}

func (p *Pool) notifyHealth(key, state string) {
	if fn := p.health.Load(); fn != nil {
		(*fn)(key, state)
	}
}

func poolKey(cfg Config) string {
	return fmt.Sprintf("%s@%s:%d", cfg.User, cfg.Host, cfg.Port)
}

// acquire 取一条可用连接，refs 加一。reused 表示是否复用了已有连接
// （复用时不会触发认证，也不会触发主机指纹回调）。
func (p *Pool) acquire(cfg Config) (*connHandle, error) {
	key := poolKey(cfg)

	// 最多两轮：一轮用于常规路径，第二轮覆盖"刚建好就被对端关掉"的极端情况。
	for attempt := 0; attempt < 2; attempt++ {
		if e := p.take(key); e != nil {
			return &connHandle{client: e.client, key: key, gone: e.gone, reused: true}, nil
		}

		created, dialErr := p.dialShared(cfg, key)
		if dialErr != nil {
			return nil, dialErr
		}

		p.mu.Lock()
		e, ok := p.conns[key]
		if !ok {
			p.mu.Unlock()
			continue // 握手成功但连接随即失效，重来一轮
		}
		// 创建者登记时已经占了一个引用，等待者要自己补一个。
		if !created {
			e.refs++
		}
		p.mu.Unlock()
		return &connHandle{client: e.client, key: key, gone: e.gone, reused: !created}, nil
	}

	return nil, errors.New("连接刚建立就被对端关闭，请稍后重试")
}

// dialShared 建立连接，同一个 key 的并发调用共享一次握手。
// created 表示本次调用是真正拨号的那一个。
func (p *Pool) dialShared(cfg Config, key string) (created bool, err error) {
	p.mu.Lock()
	if call, ok := p.inflight[key]; ok {
		p.mu.Unlock()
		<-call.done
		return false, call.err
	}
	call := &dialCall{done: make(chan struct{})}
	p.inflight[key] = call
	p.mu.Unlock()

	client, dialErr := safeDial(cfg)

	p.mu.Lock()
	delete(p.inflight, key)
	var entry *pooledConn
	if dialErr == nil {
		entry = &pooledConn{
			client: client,
			key:    key,
			refs:   1,
			gone:   make(chan struct{}),
			stop:   make(chan struct{}),
		}
		p.conns[key] = entry
		p.live[client] = entry
	}
	call.err = dialErr
	close(call.done)
	p.mu.Unlock()

	if entry != nil {
		go p.watch(entry)
		go p.keepAlive(entry)
	}
	return true, dialErr
}

// safeDial 保证 dialClient 一定返回：握手代码如果 panic，等待这条连接的
// 其它请求会永远挂在 call.done 上——那正是"再也连不上"的表现。
func safeDial(cfg Config) (client *ssh.Client, err error) {
	defer func() {
		if r := recover(); r != nil {
			client, err = nil, fmt.Errorf("建立 SSH 连接时内部错误：%v", r)
		}
	}()
	return dialClient(cfg)
}

// take 取一条确认还能用的连接并加引用；池里没有、或连接已经僵死时返回 nil。
//
// 必须先探活再复用：远端 shell 退出、网络中断之后，ssh.Client 对象还在，
// 但底层连接已经废了。直接拿出来 NewSession 会失败，而失败后又回到池里，
// 于是"退出之后再也连不上"——这正是这个函数存在的理由。
func (p *Pool) take(key string) *pooledConn {
	p.mu.Lock()
	e, ok := p.conns[key]
	if ok {
		e.refs++ // 先占住，避免探活期间被其他 goroutine 释放
	}
	p.mu.Unlock()
	if !ok {
		return nil
	}

	if probeAlive(e) {
		return e
	}

	// 探活失败**不等于**连接已死：链路可能只是慢，或者对端正在忙着
	// （磁盘 IO、swap、CPU 打满时会话循环会被拖住几秒）。这里只把它
	// 从"可复用"里摘掉，**绝不关闭**——这条连接上还挂着用户正在用的
	// 终端，杀掉它等于让所有标签一起闪断，用户还得重新登录。
	// 真死了由心跳在一个周期内收掉，那时会自动重连。
	p.evict(e)
	p.release(e.key, e.client)
	return nil
}

// probeAlive 判断连接还能不能复用。
//
// 失败后会再用更宽的预算重试一次：一次 1.5 秒没回包，在跨国链路或
// 跳板机前段是常态，直接判定为死会让"每开一个新标签就重新认证一遍"。
func probeAlive(e *pooledConn) bool {
	if e.client == nil {
		return false
	}
	if probeOnce(e) {
		return true
	}
	// 第二次给双倍预算。仍然失败才认为这条连接不可复用。
	return probeOnce(e)
}

func probeOnce(e *pooledConn) bool {
	// 心跳正在飞（它持着 x/crypto 的全局请求锁）：这次探活没有发出任何
	// 字节，不能据此判定连接状态，按"活着"处理——真有问题心跳会先发现。
	if !e.pingMu.TryLock() {
		return true
	}
	defer e.pingMu.Unlock()
	return ping(e.client, probeTimeout)
}

// evict 把连接从"可复用"里摘出去，但不关闭它。
// 已经有了引用的会话继续安全地用它，新会话去建立新连接。
func (p *Pool) evict(e *pooledConn) {
	p.mu.Lock()
	if cur, ok := p.conns[e.key]; ok && cur == e {
		delete(p.conns, e.key)
	}
	p.mu.Unlock()
}

// drop 无条件把连接从池里摘掉并关闭。
// 与 release 的区别：release 依赖引用计数，drop 用于"这条连接已经确定不可用"
// 的场合，此时计数可能已经不准，必须强删。
//
// 故意不设 byUs：这是链路故障路径，watch 必须能把它标成 gone，
// 这样这条连接上的会话才会报 code<0 并触发自动重连。
func (p *Pool) drop(key string, client *ssh.Client) {
	if client == nil {
		return
	}
	p.mu.Lock()
	if cur, ok := p.conns[key]; ok && cur.client == client {
		delete(p.conns, key)
	}
	e := p.live[client]
	if e != nil {
		delete(p.live, client)
	}
	p.mu.Unlock()

	if e != nil {
		e.stopKeepAlive()
	}
	_ = client.Close()
}

// readmit 把一条曾经被摘出复用池、但心跳证明还活着的连接放回去。
//
// 探活失败会把连接 evict 掉（为了避免误杀），但如果链路只是慢了一下，
// 心跳随后成功——这时不收回复用资格，就等于每次网络抖动都要为之后的
// 每个新标签多付一次完整认证（密码/密钥/堡垒机二次验证）。
func (p *Pool) readmit(e *pooledConn) {
	p.mu.Lock()
	if _, taken := p.conns[e.key]; !taken && p.live[e.client] == e && !e.byUs.Load() {
		p.conns[e.key] = e
	}
	p.mu.Unlock()
}

// watch 等连接结束，必要时标记掉线，并把它从池里摘掉。
func (p *Pool) watch(e *pooledConn) {
	_ = e.client.Wait()
	// 不是我们关的 → 链路自己断了（对端 reset、网络中断）。
	if !e.byUs.Load() {
		e.markGone()
	}
	e.stopKeepAlive()

	p.mu.Lock()
	if cur, ok := p.conns[e.key]; ok && cur == e {
		delete(p.conns, e.key)
	}
	// 连接已经终结，台账里不能再留它，否则下一次同 key 的连接会被
	// 这个永远不会归零的引用挡住。
	if p.live[e.client] == e {
		delete(p.live, e.client)
	}
	p.mu.Unlock()
}

// keepAlive 定期向服务端发心跳，避免 NAT/防火墙把空闲连接掐掉。
// 同一条连接上的所有会话共享这一路心跳。
//
// 它同时是"发现半死连接"的唯一手段：TCP 半开时读不会报错，只有下一次
// 写才会暴露。心跳失败即认定掉线并关闭，上层会按断线处理并自动重连。
func (p *Pool) keepAlive(e *pooledConn) {
	ticker := time.NewTicker(keepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stop:
			return
		case <-ticker.C:
		}
		if !keepAliveTick(e) {
			// 先把"为什么断"告诉上层，再让会话各自收尾。没有这一步，
			// 用户只能看到一句笼统的"连接已断开"，分不清是自己敲了
			// exit、服务器重启，还是笔记本刚从睡眠里醒过来。
			p.notifyHealth(e.key, "dead")
			return
		}
		p.readmit(e)
	}
}

// keepAliveTick 跑一次心跳，返回 false 表示这条连接已经终结、
// 心跳 goroutine 应当退出。独立成函数是为了让"我们主动关闭绝不 markGone"
// 这条不变式可以直接被单测锁住。
//
// 为什么一次失败就收尾、不做"连续 N 次失败才断"（OpenSSH 的
// ClientAliveCountMax 语义）：x/crypto 发带 wantReply 的全局请求时会
// 一直持着 mux 的全局请求锁等回包，超时后那个 goroutine 还留在锁里。
// 我们除了关闭连接没有别的办法让它醒过来，也就无法"再试一次"。
// 与其假装支持重试，不如老实一次判定——前提是探活必须真的发出去了
// （见 probeOnce 的 pingMu 互斥）。
func keepAliveTick(e *pooledConn) bool {
	e.pingMu.Lock()
	ok := ping(e.client, keepAliveTimeout)
	e.pingMu.Unlock()
	if ok {
		return true
	}
	// 心跳失败有两种成因：链路真断了，或者是我们自己刚 release 收尾
	// （引用归零主动 close）。后者绝不能 markGone——gone 一关，
	// 同一条连接上还在 transportGone 窗口里的会话会被误判成掉线，
	// 用户刚退出就触发自动重连。与 watch 的判定保持一致。
	if !e.byUs.Load() {
		e.markGone()
		_ = e.client.Close()
	}
	return false
}

// AcquireRaw 取一条连接但**不建 shell 会话**，供 SFTP 等子系统复用。
// 返回的 release 必须在用完后调用：引用计数归零连接才收尾。
// 认证、指纹校验、single-flight、探活与 Dial 共用同一套逻辑——
// SFTP 传输与终端会话因此共享同一条已认证的 TCP 连接。
func (p *Pool) AcquireRaw(cfg Config) (*ssh.Client, func(), error) {
	h, err := p.acquire(cfg)
	if err != nil {
		return nil, nil, err
	}
	client := h.client
	return client, func() { p.release(h.key, client) }, nil
}

// release 减少引用；归零即关闭连接。
//
// 通过 client 指针在 live 台账里查找，而不是直接查 conns：连接可能
// 已经被 evict（探活失败摘出复用池）或 drop，此时它仍然活着、仍然
// 被会话持有着，引用必须照常结算，否则连接永远关不掉。
func (p *Pool) release(key string, client *ssh.Client) {
	if client == nil {
		return
	}
	p.mu.Lock()
	e := p.live[client]
	if e == nil {
		p.mu.Unlock()
		return
	}
	e.refs--
	last := e.refs <= 0
	peer := e.key
	if peer == "" {
		peer = key
	}
	if last {
		// 会话正常结束、引用归零：这是我们主动收尾，不是掉线。
		e.byUs.Store(true)
		delete(p.live, client)
		if cur, ok := p.conns[peer]; ok && cur == e {
			delete(p.conns, peer)
		}
	}
	p.mu.Unlock()

	if last {
		e.stopKeepAlive()
		_ = client.Close()
	}
}

// Close 关闭所有连接，进程退出时调用。
func (p *Pool) Close() {
	p.mu.Lock()
	entries := make([]*pooledConn, 0, len(p.live))
	for _, e := range p.live {
		entries = append(entries, e)
	}
	p.conns = map[string]*pooledConn{}
	p.live = map[*ssh.Client]*pooledConn{}
	p.inflight = map[string]*dialCall{}
	p.mu.Unlock()

	for _, e := range entries {
		e.byUs.Store(true)
		e.stopKeepAlive()
		_ = e.client.Close()
	}
}

// Stats 返回当前连接数，用于诊断。
func (p *Pool) Stats() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

// Live 返回存活连接总数（含已摘出复用池、仍在为会话服务的那部分）。
func (p *Pool) Live() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.live)
}
