// Command yuzu-agent 是 MPV 播放代理：常驻进程，加入房间后把
// 服务器权威播放状态渲染到本地 MPV。纯收听，不提供控制能力。
//
// 同步策略（spec-v1 §2.2）：
//
//	should_be < 0    → 起播提前量窗口：装载并暂停待命，到点解除暂停
//	|漂移| > 150ms  → 直接 seek
//	// 30–150ms        → 调 speed（0.98–1.02）缓追  // REMOVED: 变速影响听感，见 spec-v1 讨论。纯 seek 方案
//	< 30ms          → 不动
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/youwenqwq/yuzu-jukebox/internal/client"
)

// agentVersion 上报给管理面的版本号。
const agentVersion = "1.0.0"

func main() {
	var (
		server  = flag.String("server", envOr("YUZU_SERVER", "http://127.0.0.1:8080"), "server base URL")
		key     = flag.String("key", envOr("YUZU_PLAYER_KEY", ""), "persistent Player key (required)")
		mpvPath = flag.String("mpv", "mpv", "mpv binary path")
		socket  = flag.String("socket", filepath.Join(os.TempDir(), "yuzu-agent.sock"), "mpv IPC socket path")
		ao      = flag.String("ao", "", "mpv audio output (e.g. null for headless testing)")
	)
	flag.Parse()
	if *key == "" {
		log.Fatal("-key required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, *server, *key, *mpvPath, *socket, *ao); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, server, playerKey, mpvPath, socket, ao string) error {
	// MPV 只启动一次，跨重连存活。重连成功后服务器会推送播放快照，
	// 代理把快照重新渲染进去（loadedRef 每会话重置，强制刷新）。
	os.Remove(socket)
	mpv, err := startMPV(ctx, mpvPath, socket, ao)
	if err != nil {
		return err
	}
	defer mpv.Kill()
	log.Printf("mpv started (ipc: %s)", socket)

	// 断线重连（spec-v1 §9.4）：指数退避 1s→30s；会话存活超 10s 视
	// 为连接曾稳定，退避重置。
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for {
		start := time.Now()
		err := session(ctx, server, playerKey, mpv)
		mpv.Stop()
		if ctx.Err() != nil {
			return nil // 主动退出
		}
		if time.Since(start) > 10*time.Second {
			backoff = time.Second
		}
		log.Printf("session ended: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// session 一次连接的完整生命周期：连接 → 校时 → Player 认证 → 服务端分配 → 渲染。
// 任何环节失败都返回错误，由 run 决定重连。
func session(ctx context.Context, server, playerKey string, mpv *mpvClient) error {
	// 1. 协议连接：校时 → Player Key 认证 → 上报设备能力
	cli, err := client.Dial(ctx, server)
	if err != nil {
		return err
	}
	defer cli.Close()
	if err := cli.ClockSync(ctx, 5); err != nil {
		return err
	}
	identity, err := cli.AuthPlayer(ctx, playerKey)
	if err != nil {
		return err
	}
	device := "yuzu-agent"
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		device = hostname
	}
	playerID, err := cli.PlayerHello(ctx, device, agentVersion, []string{"volume", "mute", "sync_start"})
	if err != nil {
		return err
	}
	log.Printf("registered as player %s (%s); waiting for server Room assignment", playerID, identity.Name)
	reportState := func() {
		vol, verr := mpv.Volume()
		muted, merr := mpv.Muted()
		if verr == nil && merr == nil {
			_ = cli.SendPlayerState(int(vol+0.5), muted)
		}
	}
	reportState()

	// 3. 状态渲染 + 周期校偏
	var (
		cur           client.Playback // 最近一次服务器播放状态
		loadedRef     string          // 当前已 loadfile 的 track
		loadedEntryID string          // 区分同一 track_ref 在队列中的重复播放
		readyReported bool            // 当前 preparing entry 已上报 player.ready
	)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	readyTicker := time.NewTicker(100 * time.Millisecond)
	defer readyTicker.Stop()

	// 防抖：快速连续的 playback.changed（如管理员连切）塌缩成最后一次 apply。
	// 否则每次 skip 都会触发一次完整的 loadfile + 探测下载 + 校偏，
	// 除了最后一首其余全是浪费。
	//
	// 前沿触发：静默期后的第一次变更立即生效——常见的单次切歌白等一个窗口
	// 就是一个窗口的头部损失，且会挤占服务端给的起播提前量。只有窗口内
	// 后续切到不同 entry 的变更才合并到尾部；同一 entry 的传输控制立即应用。
	const debounceWindow = 400 * time.Millisecond
	applyCh := make(chan client.Playback, 1)
	startCh := make(chan struct{}, 1)
	var debounce *time.Timer
	var startTimer *time.Timer
	var lastApply time.Time
	syncer := &driftSyncer{}

	// cancelStart 撤销待命中的预定起播，防止旧定时器在新状态上开声。
	cancelStart := func() {
		if startTimer != nil {
			startTimer.Stop()
			startTimer = nil
		}
		select {
		case <-startCh:
		default:
		}
	}

	apply := func(pb client.Playback) {
		lastApply = time.Now()
		cancelStart()
		cur = pb
		if pb.Current == nil {
			loadedRef = ""
			loadedEntryID = ""
			readyReported = false
			syncer.reset()
			mpv.Stop()
			return
		}
		shouldMs := pb.ShouldBeMs(cli.ServerNow())
		leadIn := pb.Playing && shouldMs < 0
		if pb.Preparing || leadIn {
			// 先暂停再装载：pause 是全局属性、跨 loadfile 保持，
			// 否则 loadfile 与 SetPause 之间会漏出开头几毫秒。
			mpv.SetPause(true)
		}
		if pb.Current.TrackRef != loadedRef || pb.Current.EntryID != loadedEntryID {
			// 开播即定位到房间当前进度，避免从 0 播一秒再大跳。
			// 提前量窗口内（leadIn）曲目尚未开始，从头装载。
			startSec := float64(shouldMs) / 1000
			if startSec < 0 {
				startSec = 0
			}
			if err := mpv.LoadFile(server+pb.Current.StreamURL, startSec); err != nil {
				log.Printf("loadfile: %v", err)
				return
			}
			loadedRef = pb.Current.TrackRef
			loadedEntryID = pb.Current.EntryID
			readyReported = false
			// loadfile may return before its initial seek and buffering have
			// settled. Require advancing samples before learning a baseline.
			syncer.waitForSettlement()
			mpv.SetSpeed(1.0) // 上一首可能残留变速
			log.Printf("loaded %s (%s)", pb.Current.Title, pb.Current.TrackRef)
		}
		if pb.Preparing {
			// 服务端尚未启动房间时间线。保持 0 点静默预载；readyTicker 在
			// MPV 文件与缓存都可用后上报 player.ready。
			mpv.SetPause(true)
			syncer.reset()
			return
		}
		readyReported = false
		if leadIn {
			// 起播提前量（spec-v1 §2.2）：装载完成后保持暂停占住这段窗口，
			// 到 position 0 时刻解除暂停——头部不再被装载延迟吃掉。
			// playing=false 时不排定，等服务端 resume 推新状态重新计时。
			if pb.Playing {
				startTimer = time.AfterFunc(time.Duration(-shouldMs)*time.Millisecond, func() {
					select {
					case startCh <- struct{}{}:
					default:
					}
				})
				log.Printf("lead-in: starting in %dms", -shouldMs)
			}
			return
		}
		mpv.SetPause(!pb.Playing)
		correct(mpv, cli, pb, syncer)
	}

	// scheduleApply 前沿触发 + 尾部合并，见 debounceWindow 说明。
	scheduleApply := func(pb client.Playback) {
		if debounce != nil {
			debounce.Stop()
			debounce = nil
		}
		// 防抖只用于快速连续切歌。同一 entry 的 pause/resume/seek，以及
		// ready 屏障释放，都必须立即落地；否则一次暂停最多会白等 400ms。
		if samePlaybackEntry(cur, pb) {
			apply(pb)
			return
		}
		if wait := debounceWindow - time.Since(lastApply); wait > 0 {
			debounce = time.AfterFunc(wait, func() {
				select {
				case applyCh <- pb:
				default:
				}
			})
			return
		}
		apply(pb) // 与主循环同一 goroutine，直接落地
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case m, ok := <-cli.Events():
			if !ok {
				return fmt.Errorf("connection lost")
			}
			switch m.Type {
			case "playback.changed":
				pb, err := client.ParsePlayback(m)
				if err == nil {
					scheduleApply(pb)
				}
			case "room.left":
				if debounce != nil {
					debounce.Stop()
					debounce = nil
				}
				cancelStart()
				cur = client.Playback{}
				loadedRef = ""
				loadedEntryID = ""
				readyReported = false
				syncer.reset()
				mpv.Stop()
				log.Printf("Room assignment removed")
			case "player.command":
				op, value, err := client.ParsePlayerCommand(m)
				if err != nil {
					break
				}
				switch op {
				case "set_volume":
					var v float64
					if json.Unmarshal(value, &v) == nil {
						mpv.SetVolume(v)
						log.Printf("player.command: volume -> %.0f", v)
					}
				case "set_mute":
					var v bool
					if json.Unmarshal(value, &v) == nil {
						mpv.SetMute(v)
						log.Printf("player.command: mute -> %v", v)
					}
				}
				reportState()
			}
		case pb := <-applyCh:
			apply(pb)
		case <-startCh:
			// 预定起播时刻到达。基线从这一刻的读数重新学起。
			startTimer = nil
			if cur.Current == nil || !cur.Playing {
				break
			}
			mpv.SetPause(false)
			syncer.waitForSettlement()
		case <-ticker.C:
			// 提前量窗口内曲目还没开声，不参与校偏（应播位置为负）。
			if cur.Current != nil && cur.Playing && cur.ShouldBeMs(cli.ServerNow()) >= 0 {
				correct(mpv, cli, cur, syncer)
			}
		case <-readyTicker.C:
			if cur.Current == nil || !cur.Preparing || readyReported ||
				cur.Current.EntryID != loadedEntryID {
				break
			}
			ready, err := mpv.ReadyToPlay()
			if err != nil || !ready {
				break
			}
			if err := cli.SendPlayerReady(cur.Current.EntryID); err != nil {
				return fmt.Errorf("report player ready: %w", err)
			}
			readyReported = true
			log.Printf("ready for synchronized start: %s", cur.Current.EntryID)
		}
	}
}

func samePlaybackEntry(current, next client.Playback) bool {
	return current.Current != nil && next.Current != nil &&
		current.Current.EntryID != "" && current.Current.EntryID == next.Current.EntryID
}

// driftSyncer 用基线学习区分真实漂移与测量偏差。
//
// 背景：MPV 的 audio-pts 已计入音频驱动延迟，但仍会有小幅稳定读数偏差。
// 同步起播屏障先排除网络加载时间；首个稳定样本只允许在 150ms 内学为
// 基线，更大的值是可闻的首播迟到，必须 seek，而不是伪装成设备延迟。
type driftSyncer struct {
	baseline       int64 // 已学习的测量偏差
	hasBaseline    bool  // 基线是否已建立
	waitingMotion  bool  // load/seek 后等待 audio-pts 稳定前进
	hasMotionPoint bool
	motionPosition int64
	motionAt       time.Time
}

func (s *driftSyncer) reset() {
	s.baseline = 0
	s.hasBaseline = false
	s.waitingMotion = false
	s.hasMotionPoint = false
	s.motionPosition = 0
	s.motionAt = time.Time{}
}

func (s *driftSyncer) waitForSettlement() {
	s.reset()
	s.waitingMotion = true
}

const (
	seekThreshold         = 150 // 超过即 seek（校准后同样适用）
	uncalibratedThreshold = 150 // 未校准时也不吸收可闻的首播落后
	motionTolerance       = 500 // 连续样本相对墙钟推进量允许的抖动
	minMotionWindow       = 250 * time.Millisecond
	// speedThreshold = 30  // REMOVED: 变速影响听感，不再使用。纯 seek 方案
)

type driftDecision struct {
	seek       bool
	targetMs   int64
	calibrated bool
	baseline   int64
}

// observe consumes one position sample. A load/seek is considered settled
// only after two samples advance at roughly the authoritative playback rate.
// Frozen buffering samples and in-flight seek samples never become a baseline.
func (s *driftSyncer) observe(actualMs, shouldMs int64, rate float64, settled bool, now time.Time) driftDecision {
	if !settled {
		// Buffering or an in-flight seek invalidates the next isolated sample.
		// Preserve an established device bias, but require advancing samples
		// again before deciding whether a correction is necessary.
		s.waitingMotion = true
		s.hasMotionPoint = false
		return driftDecision{}
	}

	if s.waitingMotion {
		if !s.hasMotionPoint {
			s.hasMotionPoint = true
			s.motionPosition = actualMs
			s.motionAt = now
			return driftDecision{}
		}

		elapsed := now.Sub(s.motionAt)
		if elapsed < minMotionWindow {
			return driftDecision{}
		}
		expectedAdvance := int64(float64(elapsed.Milliseconds()) * rate)
		actualAdvance := actualMs - s.motionPosition
		s.motionPosition = actualMs
		s.motionAt = now
		if abs64(actualAdvance-expectedAdvance) > motionTolerance {
			return driftDecision{}
		}
		s.waitingMotion = false
		s.hasMotionPoint = false
	}

	drift := actualMs - shouldMs
	if !s.hasBaseline {
		if abs64(drift) > uncalibratedThreshold {
			s.waitForSettlement()
			return driftDecision{seek: true, targetMs: shouldMs}
		}
		s.baseline = drift
		s.hasBaseline = true
		return driftDecision{calibrated: true, baseline: drift}
	}

	corrected := drift - s.baseline
	if abs64(corrected) <= seekThreshold {
		return driftDecision{}
	}
	targetMs := shouldMs + s.baseline
	if targetMs < 0 {
		targetMs = 0
	}
	baseline := s.baseline
	s.waitForSettlement()
	return driftDecision{seek: true, targetMs: targetMs, baseline: baseline}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// correct 按漂移量纠正；未校准时先做一次绝对对齐再学基线。
// 仅 seek，不调速（变速影响听感）。
func correct(mpv *mpvClient, cli *client.Client, pb client.Playback, syncer *driftSyncer) {
	if pb.Current == nil || !pb.Playing {
		return
	}
	shouldMs := pb.ShouldBeMs(cli.ServerNow())
	if shouldMs < 0 {
		return // 起播提前量窗口内，曲目还没开始，无从校偏
	}
	actualMs, settled, err := mpv.PlaybackSample()
	if err != nil {
		return // 文件刚加载，time-pos 暂不可用
	}
	decision := syncer.observe(actualMs, shouldMs, pb.Rate, settled, time.Now())
	if decision.calibrated {
		log.Printf("calibrated: output latency bias %dms", decision.baseline)
	}
	if decision.seek {
		log.Printf("drift correction: seeking to %dms (bias %dms)", decision.targetMs, decision.baseline)
		mpv.SeekTo(float64(decision.targetMs) / 1000)
	}
	mpv.SetSpeed(1.0)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
