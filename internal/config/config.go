package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/v2"
)

type Config struct {
	ServerHost      string
	ServerPort      int
	AppBaseUrl      string
	MaxIdleAppConns int
	MaxPushBytes    int
	// ShutdownTimeout is how long the connections, the pushes and the relays have to end after the signal to stop.
	ShutdownTimeout      time.Duration
	Push                 PushSettings
	Connect              ConnectSettings
	Relay                RelaySettings
	Cluster              ClusterSettings
	AckNewConnWithConnId bool
	LoadBalancerAddress  string // TODO: remove this
	// InstanceAddr is the host:port other cluster members use to reach this instance
	// over HTTP, to forward requests. When it is empty, cluster.NewMember composes it from
	// WSGW_INSTANCE_IPADDRESS + WSGW_SERVER_PORT.
	InstanceAddr string
	// ValkeyURL turns cluster mode on. When it is empty, the gateway runs as a single instance.
	ValkeyURL            string
	OtlpEndpoint         string
	OtlpServiceNamespace string
	OtlpServiceName      string
	OtlpTraceSampleAll   bool
}

const envNamePrefix = "WSGW_"

const DefaultMaxIdleAppConns = 1024

// DefaultMaxPushBytes is the largest push the gateway accepts by default, as in wsgw-jakarta.
const DefaultMaxPushBytes = 256 * 1024

// DefaultShutdownTimeout leaves time to send the last metrics and traces, before Kubernetes kills the process: 30 s
// after the signal, by default.
const DefaultShutdownTimeout = 20 * time.Second

// PushSettings are the knobs of the PUSH flow, with the names and defaults of wsgw-jakarta (docs/backpressure.md,
// sections 2.2 and 2.3 there).
type PushSettings struct {
	// RegistrationWaitTimeout is how long a push waits for its connection to finish establishing.
	RegistrationWaitTimeout time.Duration
	// SendLockTimeout is how long a push waits for the connection's send path to free up, before it fails with 429.
	SendLockTimeout time.Duration
	// SendLockTimeoutCountWindow, SendLockTimeoutsPreemptThreshold: more than the threshold of send-lock timeouts on one
	// connection within one window make the gateway shed pushes to that connection with 503...
	SendLockTimeoutCountWindow       time.Duration
	SendLockTimeoutsPreemptThreshold int
	// SendLockTimeoutPreemptHoldDown ...for this long.
	SendLockTimeoutPreemptHoldDown time.Duration
}

// ConnectSettings are the knobs of the CONNECT flow, with the names and defaults of wsgw-jakarta (docs/backpressure.md,
// section 2.4 there).
type ConnectSettings struct {
	// MaxInFlightConnects bounds the connects awaiting the app's answer. Above it, connects are refused with 503.
	MaxInFlightConnects int
	// DefaultAdmissionHoldDown is the Retry-After of that 503 when there is no recent connect latency to estimate it
	// from.
	DefaultAdmissionHoldDown time.Duration
	// ConnectFailureCountWindow, ConnectFailurePreemptThreshold: more than the threshold of failed establishments
	// (timeouts on the app's connect, and registration timeouts) within one window make the gateway shed new
	// connections with 503...
	ConnectFailureCountWindow      time.Duration
	ConnectFailurePreemptThreshold int
	// ConnectPreemptHoldDown ...for this long.
	ConnectPreemptHoldDown time.Duration
	// ConnectWaitTimeout is how long the gateway waits for the app's answer to a connect, before it answers 504.
	ConnectWaitTimeout time.Duration
}

// DefaultConnectSettings are wsgw-jakarta's defaults.
var DefaultConnectSettings = ConnectSettings{
	MaxInFlightConnects:            10000,
	DefaultAdmissionHoldDown:       10 * time.Second,
	ConnectFailureCountWindow:      30 * time.Second,
	ConnectFailurePreemptThreshold: 30,
	ConnectPreemptHoldDown:         30 * time.Second,
	ConnectWaitTimeout:             10 * time.Second,
}

// RelaySettings are the knobs of the RELAY flow, with the names and defaults of wsgw-jakarta (docs/backpressure.md,
// section 2.5 there).
type RelaySettings struct {
	// AppwardDispatcherQueueSize bounds the frames of one connection that wait to be relayed to the app.
	AppwardDispatcherQueueSize int
	// RelayEnqueueTimeout is how long a frame waits for space in that queue, with reading from the client stopped,
	// before it is dropped. The default covers the longest stall that one slow message can cause with the other
	// defaults: 3 x 10 s + 2 x 0.5 s.
	RelayEnqueueTimeout time.Duration
	// RelayResponseTimeout is how long the gateway waits for the app to accept a relayed message.
	RelayResponseTimeout time.Duration
	// MaxRelayRetries is how many times a message is sent again after a timeout, before it is dropped. It can be 0.
	MaxRelayRetries int
	// RelayRetryInterval is how long the gateway waits before each retry.
	RelayRetryInterval time.Duration
	// RelayRetryBudget is the share of the relay attempts within one RelayRetryBudgetWindow that may be retries, over
	// all connections: from 0 to 1. The first retry in each window is always allowed.
	RelayRetryBudget       float64
	RelayRetryBudgetWindow time.Duration
}

// DefaultRelaySettings are wsgw-jakarta's defaults.
var DefaultRelaySettings = RelaySettings{
	AppwardDispatcherQueueSize: 1024,
	RelayEnqueueTimeout:        40 * time.Second,
	RelayResponseTimeout:       10 * time.Second,
	MaxRelayRetries:            2,
	RelayRetryInterval:         500 * time.Millisecond,
	RelayRetryBudget:           0.1,
	RelayRetryBudgetWindow:     30 * time.Second,
}

// ClusterSettings are how the instances of a cluster notice that one of them has died.
type ClusterSettings struct {
	// HeartbeatInterval is how often an instance renews its heartbeat.
	HeartbeatInterval time.Duration
	// HeartbeatTTL is how long after its last heartbeat an instance is taken for dead. It has to be longer than
	// HeartbeatInterval: several times as long, so that a missed heartbeat or two don't matter.
	HeartbeatTTL time.Duration
}

var DefaultClusterSettings = ClusterSettings{
	HeartbeatInterval: 5 * time.Second,
	HeartbeatTTL:      15 * time.Second,
}

// DefaultPushSettings are wsgw-jakarta's defaults.
var DefaultPushSettings = PushSettings{
	RegistrationWaitTimeout:          10 * time.Second,
	SendLockTimeout:                  10 * time.Second,
	SendLockTimeoutCountWindow:       30 * time.Second,
	SendLockTimeoutsPreemptThreshold: 3,
	SendLockTimeoutPreemptHoldDown:   30 * time.Second,
}

func GetConfig(args []string) Config {
	var k = koanf.New(".")
	k.Load(env.Provider(".", env.Opt{
		Prefix: envNamePrefix,
		TransformFunc: func(k, v string) (string, any) {
			// Transform the key.
			k = strings.TrimPrefix(k, envNamePrefix)

			// Transform the value into slices, if they contain spaces.
			// Eg: MYVAR_TAGS="foo bar baz" -> tags: ["foo", "bar", "baz"]
			if strings.Contains(v, " ") {
				return k, strings.Split(v, " ")
			}

			return k, v
		},
	}), nil)
	return Config{
		ServerHost:           k.String("SERVER_HOST"),
		ServerPort:           k.Int("SERVER_PORT"),
		AppBaseUrl:           k.String("APP_BASE_URL"),
		MaxIdleAppConns:      positiveInt(k, "MAX_IDLE_APP_CONNS", DefaultMaxIdleAppConns),
		MaxPushBytes:         positiveInt(k, "MAX_PUSH_BYTES", DefaultMaxPushBytes),
		ShutdownTimeout:      positiveDuration(k, "SHUTDOWN_TIMEOUT", DefaultShutdownTimeout),
		Push:                 readPushSettings(k),
		Connect:              readConnectSettings(k),
		Relay:                readRelaySettings(k),
		Cluster:              readClusterSettings(k),
		AckNewConnWithConnId: k.Bool("ACK_NEW_CONN_WITH_CONN_ID"),
		LoadBalancerAddress:  k.String("LOAD_BALANCER_ADDRESS"),
		InstanceAddr:         k.String("INSTANCE_ADDR"),
		ValkeyURL:            k.String("VALKEY_URL"),
		OtlpEndpoint:         k.String("OTLP_ENDPOINT"),
		OtlpServiceNamespace: k.String("OTLP_SERVICE_NAMESPACE"),
		OtlpServiceName:      k.String("OTLP_SERVICE_NAME"),
		OtlpTraceSampleAll:   k.Bool("OTLP_TRACE_SAMPLE_ALL"),
	}
}

// positiveInt returns the setting's value, or defaultValue if it isn't set. It panics if the value isn't a positive
// integer, so that a mistyped setting stops the gateway at startup instead of being replaced with the default.
func positiveInt(k *koanf.Koanf, key string, defaultValue int) int {
	return intAtLeast(k, key, 1, defaultValue)
}

// intAtLeast is positiveInt with another lower limit.
func intAtLeast(k *koanf.Koanf, key string, least int, defaultValue int) int {
	if !k.Exists(key) {
		return defaultValue
	}
	text := k.String(key)
	value, err := strconv.Atoi(text)
	if err != nil || value < least {
		panic(fmt.Sprintf("%s%s must be an integer, at least %d, not %q", envNamePrefix, key, least, text))
	}
	return value
}

// floatBetween0And1 returns the setting's value, or defaultValue if it isn't set. It panics if the value isn't a number from 0 to 1.
func floatBetween0And1(k *koanf.Koanf, key string, defaultValue float64) float64 {
	if !k.Exists(key) {
		return defaultValue
	}
	text := k.String(key)
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || !(value >= 0 && value <= 1) { // NaN is refused, too
		panic(fmt.Sprintf("%s%s must be a number from 0 to 1, not %q", envNamePrefix, key, text))
	}
	return value
}

func readPushSettings(k *koanf.Koanf) PushSettings {
	return PushSettings{
		RegistrationWaitTimeout:          positiveDuration(k, "REGISTRATION_WAIT_TIMEOUT", DefaultPushSettings.RegistrationWaitTimeout),
		SendLockTimeout:                  positiveDuration(k, "SEND_LOCK_TIMEOUT", DefaultPushSettings.SendLockTimeout),
		SendLockTimeoutCountWindow:       positiveDuration(k, "SEND_LOCK_TIMEOUT_COUNT_WINDOW", DefaultPushSettings.SendLockTimeoutCountWindow),
		SendLockTimeoutsPreemptThreshold: positiveInt(k, "SEND_LOCK_TIMEOUTS_PREEMPT_THRESHOLD", DefaultPushSettings.SendLockTimeoutsPreemptThreshold),
		SendLockTimeoutPreemptHoldDown:   positiveDuration(k, "SEND_LOCK_TIMEOUT_PREEMPT_HOLD_DOWN", DefaultPushSettings.SendLockTimeoutPreemptHoldDown),
	}
}

func readConnectSettings(k *koanf.Koanf) ConnectSettings {
	return ConnectSettings{
		MaxInFlightConnects:            positiveInt(k, "MAX_IN_FLIGHT_CONNECTS", DefaultConnectSettings.MaxInFlightConnects),
		DefaultAdmissionHoldDown:       positiveDuration(k, "DEFAULT_ADMISSION_HOLD_DOWN", DefaultConnectSettings.DefaultAdmissionHoldDown),
		ConnectFailureCountWindow:      positiveDuration(k, "CONNECT_FAILURE_COUNT_WINDOW", DefaultConnectSettings.ConnectFailureCountWindow),
		ConnectFailurePreemptThreshold: positiveInt(k, "CONNECT_FAILURE_PREEMPT_THRESHOLD", DefaultConnectSettings.ConnectFailurePreemptThreshold),
		ConnectPreemptHoldDown:         positiveDuration(k, "CONNECT_PREEMPT_HOLD_DOWN", DefaultConnectSettings.ConnectPreemptHoldDown),
		ConnectWaitTimeout:             positiveDuration(k, "CONNECT_WAIT_TIMEOUT", DefaultConnectSettings.ConnectWaitTimeout),
	}
}

func readRelaySettings(k *koanf.Koanf) RelaySettings {
	return RelaySettings{
		AppwardDispatcherQueueSize: positiveInt(k, "APPWARD_DISPATCHER_QUEUE_SIZE", DefaultRelaySettings.AppwardDispatcherQueueSize),
		RelayEnqueueTimeout:        positiveDuration(k, "RELAY_ENQUEUE_TIMEOUT", DefaultRelaySettings.RelayEnqueueTimeout),
		RelayResponseTimeout:       positiveDuration(k, "RELAY_RESPONSE_TIMEOUT", DefaultRelaySettings.RelayResponseTimeout),
		MaxRelayRetries:            intAtLeast(k, "MAX_RELAY_RETRIES", 0, DefaultRelaySettings.MaxRelayRetries),
		RelayRetryInterval:         positiveDuration(k, "RELAY_RETRY_INTERVAL", DefaultRelaySettings.RelayRetryInterval),
		RelayRetryBudget:           floatBetween0And1(k, "RELAY_RETRY_BUDGET", DefaultRelaySettings.RelayRetryBudget),
		RelayRetryBudgetWindow:     positiveDuration(k, "RELAY_RETRY_BUDGET_WINDOW", DefaultRelaySettings.RelayRetryBudgetWindow),
	}
}

func readClusterSettings(k *koanf.Koanf) ClusterSettings {
	settings := ClusterSettings{
		HeartbeatInterval: positiveDuration(k, "HEARTBEAT_INTERVAL", DefaultClusterSettings.HeartbeatInterval),
		HeartbeatTTL:      positiveDuration(k, "HEARTBEAT_TTL", DefaultClusterSettings.HeartbeatTTL),
	}
	if settings.HeartbeatTTL <= settings.HeartbeatInterval {
		// The other instances would take this one for dead between two heartbeats.
		panic(fmt.Sprintf("%[1]sHEARTBEAT_TTL (%[2]s) must be longer than %[1]sHEARTBEAT_INTERVAL (%[3]s)", envNamePrefix, settings.HeartbeatTTL, settings.HeartbeatInterval))
	}
	return settings
}

// positiveDuration returns the setting's value, or defaultValue if it isn't set. The value is an ISO-8601 duration, as
// wsgw-jakarta reads it (PT10S, PT0.5S, PT1M30S), or one in Go's format (10s, 500ms). It panics if the value isn't a
// positive duration in either format.
func positiveDuration(k *koanf.Koanf, key string, defaultValue time.Duration) time.Duration {
	if !k.Exists(key) {
		return defaultValue
	}
	text := k.String(key)
	value, err := ParseDuration(text)
	if err != nil || value <= 0 {
		panic(fmt.Sprintf("%s%s must be a positive duration, such as PT10S or 10s, not %q", envNamePrefix, key, text))
	}
	return value
}

// The part of ISO-8601 that Java's Duration.parse reads: days, hours, minutes and seconds, the seconds with a fraction.
var isoDuration = regexp.MustCompile(`^([-+]?)P(?:([-+]?[0-9]+)D)?(?:T(?:([-+]?[0-9]+)H)?(?:([-+]?[0-9]+)M)?(?:([-+]?[0-9]+(?:[.,][0-9]{0,9})?)S)?)?$`)

// ParseDuration reads an ISO-8601 duration (PT10S), as Java's Duration.parse does, or one in Go's format (10s).
func ParseDuration(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	match := isoDuration.FindStringSubmatch(strings.ToUpper(text))
	if match == nil {
		return time.ParseDuration(text)
	}
	if strings.HasSuffix(match[0], "T") || match[0] == "P" || match[0] == "-P" || match[0] == "+P" {
		return 0, fmt.Errorf("not a duration: %q", text)
	}
	var total time.Duration
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if match[i+2] == "" {
			continue
		}
		n, err := strconv.ParseInt(match[i+2], 10, 64)
		if err != nil {
			return 0, err
		}
		total += time.Duration(n) * unit
	}
	if match[5] != "" {
		seconds, err := strconv.ParseFloat(strings.Replace(match[5], ",", ".", 1), 64)
		if err != nil {
			return 0, err
		}
		total += time.Duration(seconds * float64(time.Second))
	}
	if match[1] == "-" {
		total = -total
	}
	return total, nil
}

var otlpServiceInstanceId string
var otlpServiceInstanceIdOnce sync.Once

// GetOtlpServiceInstanceId returns the service.instance.id for the metrics, the traces and the logs:
// WSGW_OTLP_SERVICE_INSTANCE_ID, or the hostname. It has nothing to do with the instance ids of cluster mode.
func GetOtlpServiceInstanceId() string {
	otlpServiceInstanceIdOnce.Do(func() {
		otlpServiceInstanceId = os.Getenv(fmt.Sprintf("%s%s", envNamePrefix, "OTLP_SERVICE_INSTANCE_ID"))
		if len(otlpServiceInstanceId) == 0 {
			var err error
			if otlpServiceInstanceId, err = os.Hostname(); err != nil {
				fmt.Fprintf(os.Stderr, "failed to query hostname: %#v\n", err)
				panic(fmt.Sprintf("failed to query hostname: %v\n", err))
			}
		}
	})
	return otlpServiceInstanceId
}

const OtelScope = "github.com/pdkovacs/wsgw/-"
