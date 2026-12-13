// Package ipc defines the messages exchanged between the tray, the engine
// child processes (JSON lines over stdin/stdout) and the helper service
// (JSON request/response over a named pipe).
package ipc

import (
	"bufio"
	"encoding/json"
	"io"
	"sync"

	"sscv2/internal/buds"
	"sscv2/internal/config"
)

// ---- tray <-> engine ----------------------------------------------------------

// EngineConfig is the first line the tray writes to the engine.
type EngineConfig struct {
	FastMute        bool                 `json:"fastMute,omitempty"`
	BudsCommands    buds.ControlCommands `json:"budsCommands,omitzero"`
	Codec           string               `json:"codec"` // "aac" | "ssc"
	Headphones      string               `json:"headphones,omitempty"`
	Mouse           string               `json:"mouse,omitempty"`
	VID             uint16               `json:"vid"`
	PID             uint16               `json:"pid"`
	Volume          uint8                `json:"volume"`
	HeadphonesMuted bool                 `json:"headphonesMuted,omitempty"`
	Verbose         bool                 `json:"verbose,omitempty"`
	Debug           bool                 `json:"debug,omitempty"`
	Lang            string               `json:"lang,omitempty"`       // "ru" | "en"
	MaxMTU          bool                 `json:"maxMTU,omitempty"`     // 1017-byte media packets (Samsung Galaxy Buds2 Pro)
	AACMode         string               `json:"aacMode,omitempty"`    // "fit" | "frag"
	AACBitrate      int                  `json:"aacBitrate,omitempty"` // kbps, 0 = as high as a packet allows
	AACMaxKbps      int                  `json:"aacMaxKbps,omitempty"` // verified Auto ceiling
	SSCBitrate      int                  `json:"sscBitrate,omitempty"` // kbps, 0 = like the phone / UHQ: highest that fits
	TryUHQ          bool                 `json:"tryUhq,omitempty"`
	SSCUHQ          bool                 `json:"sscUhq,omitempty"`     // SSC UHQ (96 kHz)
	SSCMaxKbps      int                  `json:"sscMaxKbps,omitempty"` // highest working SSC kbps on these headphones (Auto), 0 = not known
	SSCCap          int                  `json:"sscCap,omitempty"`     // SSC config byte, 0 = like the phone
	// Carry: the audio routing a previous engine left in place (it was
	// stopped for a restart with Keep): this engine owns and undoes it.
	Carry *AudioCarry `json:"carry,omitempty"`
}

// NativeConfig is the first line the tray writes to the native worker.
type NativeConfig struct {
	BudsCommands   buds.ControlCommands `json:"budsCommands,omitzero"`
	Path           string               `json:"path"`
	RenderEndpoint string               `json:"renderEndpoint"`
	Device         string               `json:"device"`
	BudsProtocol   buds.Protocol        `json:"budsProtocol,omitempty"`
	StereoEndpoint string               `json:"stereoEndpoint,omitempty"`
	Stream         NativeStream         `json:"stream"`
}

type NativeStream struct {
	Generation  uint64      `json:"generation,omitempty"`
	Mode        config.Mode `json:"mode"`
	BitrateKbps int         `json:"bitrateKbps"`
	TryUHQ      bool        `json:"tryUhq,omitempty"`
	AutoAAC     bool        `json:"autoAac,omitempty"`
}

func (s NativeStream) Valid() bool {
	return s.Mode.Streaming() && s.BitrateKbps > 0
}

// AudioCarry is what an engine changed in the Windows audio setup.
type AudioCarry struct {
	MuteEndpoint string `json:"muteEndpoint,omitempty"`
}

// CodecChange selects the stream format on an active connection.
type CodecChange struct {
	AACBitrate int    `json:"aacBitrate,omitempty"`
	AACMaxKbps int    `json:"aacMaxKbps,omitempty"`
	TryUHQ     bool   `json:"tryUhq,omitempty"`
	Codec      string `json:"codec"`
	SSCUHQ     bool   `json:"sscUhq,omitempty"`
	SSCBitrate int    `json:"sscBitrate,omitempty"`
	SSCMaxKbps int    `json:"sscMaxKbps,omitempty"`
}

// CodecCapabilities records the sink's AVDTP reply, independently of whether
// a stream has been configured or listened to.
type CodecCapabilities struct {
	AAC       bool   `json:"aac"`
	SSC       bool   `json:"ssc"`
	SSCUHQ    bool   `json:"sscUhq"`
	AACMaxBps uint32 `json:"aacMaxBps,omitempty"`
	Partial   bool   `json:"partial,omitempty"`
}

type CommandKind string

const (
	CommandStop         CommandKind = "stop"
	CommandCodec        CommandKind = "codec"
	CommandEqualizer    CommandKind = "equalizer"
	CommandNoiseControl CommandKind = "noise_control"
)

// Command from tray to a playback worker.
type Command struct {
	Equalizer *uint8        `json:"equalizer,omitempty"`
	NoiseMode *uint8        `json:"noise_mode,omitempty"`
	Volume    uint8         `json:"volume,omitempty"`
	Cmd       CommandKind   `json:"cmd"`
	Addr      string        `json:"addr,omitempty"`
	On        bool          `json:"on,omitempty"`
	Keep      bool          `json:"keep,omitempty"` // stop: leave the audio routing for the next engine
	Lang      string        `json:"lang,omitempty"`
	Codec     *CodecChange  `json:"codec,omitempty"`
	Native    *NativeStream `json:"native,omitempty"`
}

// Found device from a scan.
type Found struct {
	Addr  string `json:"addr"`
	Name  string `json:"name"`
	CoD   uint32 `json:"cod"`
	RSSI  int    `json:"rssi"`
	Audio bool   `json:"audio"`
}

// EngineStatus is a full snapshot sent whenever something changes.
type EngineStatus struct {
	SinkDelay100us    uint32 `json:"sinkDelay100us,omitempty"`
	MuteEndpoint      string `json:"muteEndpoint,omitempty"`
	Phase             string `json:"phase"` // firmware|starting|connecting|streaming|waiting|idle|error|stopped
	Message           string `json:"message,omitempty"`
	StreamStartFailed bool   `json:"streamStartFailed,omitempty"`

	AdapterAddr string `json:"adapterAddr,omitempty"`
	Chip        string `json:"chip,omitempty"`
	Firmware    string `json:"firmware,omitempty"`

	Headphones        string             `json:"headphones,omitempty"`
	HeadphonesName    string             `json:"headphonesName,omitempty"`
	Battery           *buds.Level        `json:"battery,omitempty"`
	Equalizer         *uint8             `json:"equalizer,omitempty"`
	NoiseControl      *buds.NoiseControl `json:"noise_control,omitempty"`
	SSCUHQSupported   *bool              `json:"sscUhqSupported,omitempty"`
	Capabilities      *CodecCapabilities `json:"capabilities,omitempty"`
	MediaPayloadBytes int                `json:"mediaPayloadBytes,omitempty"`
	Connected         bool               `json:"connected"`
	Streaming         bool               `json:"streaming"`
	Codec             string             `json:"codec,omitempty"`
	BitrateKbps       int                `json:"bitrateKbps,omitempty"`
	SampleRate        int                `json:"sampleRate,omitempty"`
	Volume            int                `json:"volume"` // 0..127, -1 unknown
	AVRCP             bool               `json:"avrcp"`
	CaptureDevice     string             `json:"captureDevice,omitempty"`
	CaptureFormat     string             `json:"captureFormat,omitempty"`
	// What to undo if the engine dies: previous default output, speakers muted.
	Muted bool `json:"muted"`

	Mouse        string `json:"mouse,omitempty"`
	MouseState   string `json:"mouseState,omitempty"`
	MouseReports uint32 `json:"mouseReports"`

	Queue int    `json:"queue"`
	Fails uint32 `json:"fails"`
	Sent  uint64 `json:"sent"`
}

type EventKind string

const (
	EventStatus         EventKind = "status"
	EventNativePCM      EventKind = "nativePCM"
	EventNativeDelay    EventKind = "nativeDelay"
	EventNativeReady    EventKind = "nativeReady"
	EventNativeLog      EventKind = "nativeLog"
	EventNativeError    EventKind = "nativeError"
	EventNativeLinkLost EventKind = "nativeLinkLost"
	EventNativeCaps     EventKind = "nativeCaps"
	EventNativeVolume   EventKind = "nativeVolume"
	EventNativeBattery  EventKind = "nativeBattery"
)

// Event from a playback worker to the tray.
type NativeVolume struct {
	Endpoint string `json:"endpoint"`
	Level    uint8  `json:"level"`
	Muted    bool   `json:"muted"`
}

type Event struct {
	RejectedCodec *CodecChange       `json:"rejectedCodec,omitempty"`
	Equalizer     *uint8             `json:"equalizer,omitempty"`
	NoiseControl  *buds.NoiseControl `json:"noise_control,omitempty"`
	Battery       *buds.Level        `json:"battery,omitempty"`
	NativeVolume  *NativeVolume      `json:"nativeVolume,omitempty"`
	BitrateKbps   int                `json:"bitrateKbps,omitempty"`
	Codec         *CodecChange       `json:"codec,omitempty"`
	Volume        *uint8             `json:"volume,omitempty"`
	Ev            EventKind          `json:"ev"`
	Status        *EngineStatus      `json:"status,omitempty"`
	Devices       []Found            `json:"devices,omitempty"`
	Addr          string             `json:"addr,omitempty"`
	Key           string             `json:"key,omitempty"`
	KeyType       int                `json:"keyType,omitempty"`
	Name          string             `json:"name,omitempty"`
	Msg           string             `json:"msg,omitempty"`
	Native        *NativeStream      `json:"native,omitempty"`
}

// ---- tray -> helper ------------------------------------------------------------

// Request to the privileged helper.
type Request struct {
	Op          string `json:"op"` // ping|driver|test-signing|keys-read|keys-write
	VID         uint16 `json:"vid,omitempty"`
	PID         uint16 `json:"pid,omitempty"`
	WinUSB      bool   `json:"winusb,omitempty"`
	TestSigning *bool  `json:"testSigning,omitempty"`
	Adapter     string `json:"adapter,omitempty"`
	Device      string `json:"device,omitempty"`
	Key         string `json:"key,omitempty"`
	Dir         string `json:"dir,omitempty"`
	Name        string `json:"name,omitempty"`
	Debug       bool   `json:"debug,omitempty"`   // hand the op's log lines back
	Lang        string `json:"lang,omitempty"`    // language of the error messages
	Variant     string `json:"variant,omitempty"` // diagnostics: driver switch variant
}

// Response from the helper.
type Response struct {
	OK      bool            `json:"ok"`
	Error   string          `json:"error,omitempty"`
	Message string          `json:"message,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Version string          `json:"version,omitempty"`
	Log     []string        `json:"log,omitempty"`
}

// ---- line codec ------------------------------------------------------------------

// Writer writes JSON lines (safe for concurrent use).
type Writer struct {
	mu sync.Mutex
	w  io.Writer
}

func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

func (w *Writer) Write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err = w.w.Write(b)
	return err
}

// Reader reads JSON lines.
type Reader struct{ s *bufio.Scanner }

func NewReader(r io.Reader) *Reader {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), 4<<20)
	return &Reader{s: s}
}

func (r *Reader) Read(v any) error {
	if !r.s.Scan() {
		if err := r.s.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	return json.Unmarshal(r.s.Bytes(), v)
}

// Version of the program: "0.4.3 #<commit hash, 8 chars>", set by build.cmd
// through -ldflags "-X 'sscv2/internal/ipc.Version=...'".
var Version = "0.4.3 #dev"
