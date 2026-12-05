package gateway

import (
	"sync/atomic"
)

// FrameMemoryStats contains process-wide server response sizes. MaxBytesByMethod
// contains only observed, fixed gateway method identifiers. Sizes are encoded
// body bytes including an NDJSON newline, when present. Neither HTTP headers
// nor framing is counted; this does not measure delivery. SubscribeInitialBytes
// is cumulative; SubscribeInitialMaxBytes is the largest initial View frame.
type FrameMemoryStats struct {
	MaxBytesByMethod         map[string]uint64 `json:"max_bytes_by_method"`
	SubscribeInitialBytes    uint64            `json:"subscribe_initial_bytes"`
	SubscribeInitialMaxBytes uint64            `json:"subscribe_initial_max_bytes"`
}

type frameMethod uint8

const (
	frameUnknown frameMethod = iota
	framePermissions
	frameExtension
	frameWorkload
	frameRestart
	frameObservation
	frameVersion
	frameOperation
	frameAuthMethods
	frameAuthLogin
	frameAuthLogout
	frameAuthList
	frameOpen
	frameContext
	frameInspect
	frameHistoryBefore
	frameSubmit
	frameSubscribe
	frameObserveSession
	frameMethodCount
)

var framePaths = [frameMethodCount]string{
	framePermissions:   "/v1/permissions",
	frameExtension:     "/v1/extension",
	frameWorkload:      "/v1/host/workload",
	frameRestart:       "/v1/host/restart",
	frameObservation:   "/v1/observation",
	frameVersion:       "/v1/version",
	frameOperation:     "/v1/operation",
	frameAuthMethods:   "/v1/auth/methods",
	frameAuthLogin:     "/v1/auth/login",
	frameAuthLogout:    "/v1/auth/logout",
	frameAuthList:      "/v1/auth/list",
	frameOpen:          "/v1/open",
	frameContext:       "/v1/context",
	frameInspect:       "/v1/inspect",
	frameHistoryBefore: "/v1/history-before",
	frameSubmit:        "/v1/submit",
	frameSubscribe:     "/v1/subscribe",

	frameObserveSession: "/v1/observe-session",
}

var frameMethods = [frameMethodCount]string{
	framePermissions:   "permissions",
	frameExtension:     "extension",
	frameWorkload:      "host.workload",
	frameRestart:       "host.restart",
	frameObservation:   "observation",
	frameVersion:       "version",
	frameOperation:     "operation",
	frameAuthMethods:   "auth.methods",
	frameAuthLogin:     "auth.login",
	frameAuthLogout:    "auth.logout",
	frameAuthList:      "auth.list",
	frameOpen:          "open",
	frameContext:       "context",
	frameInspect:       "inspect",
	frameHistoryBefore: "history-before",
	frameSubmit:        "submit",
	frameSubscribe:     "subscribe",

	frameObserveSession: "observe-session",
}

var frameSizes struct {
	methods                  [frameMethodCount]atomic.Uint64
	initialTotal, initialMax atomic.Uint64
}

func frameMethodForPath(path string) frameMethod {
	for method := frameMethod(1); method < frameMethodCount; method++ {
		if framePaths[method] == path {
			return method
		}
	}
	return frameUnknown
}

func observeMax(counter *atomic.Uint64, n uint64) {
	for old := counter.Load(); n > old; old = counter.Load() {
		if counter.CompareAndSwap(old, n) {
			return
		}
	}
}

func (method frameMethod) observe(n uint64, subscribeInitial bool) {
	if method == frameUnknown {
		return
	}
	observeMax(&frameSizes.methods[method], n)
	if subscribeInitial {
		frameSizes.initialTotal.Add(n)
		observeMax(&frameSizes.initialMax, n)
	}
}

// FrameMemorySnapshot walks only the fixed set of product routes and returns
// independent numeric values, without retaining frame bodies or request paths.
func FrameMemorySnapshot() FrameMemoryStats {
	result := FrameMemoryStats{MaxBytesByMethod: make(map[string]uint64),
		SubscribeInitialBytes: frameSizes.initialTotal.Load(), SubscribeInitialMaxBytes: frameSizes.initialMax.Load()}
	for method := frameMethod(1); method < frameMethodCount; method++ {
		if n := frameSizes.methods[method].Load(); n != 0 {
			result.MaxBytesByMethod[frameMethods[method]] = n
		}
	}
	return result
}

// ObserveExtensionFrame counts the encoded body bytes of one product extension
// reply or NDJSON page, without receiving its action, path or body.
func ObserveExtensionFrame(bytes int64) {
	frameExtension.observe(uint64(bytes), false)
}
