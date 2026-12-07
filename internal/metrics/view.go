package metrics

// ViewRecord is one second of a viewer app's readings (Android), recorded
// in metrics-view-<time>-<pid>.bin with NewRecorderOf[ViewRecord](dir,
// "view"). Per-stream columns are for up to ViewStreams streams, slot 0 the
// focused one; the log says which peer each slot is. Counts are for that
// second.
type ViewRecord struct {
	TimeMs int64 `m:"timeMs"`    // Unix milliseconds
	App    uint8 `m:"app"`       // AppForeground, AppBackground, AppPiP
	Flags  uint8 `m:"viewFlags"` // View* bits

	// The device.
	Net        uint8  `m:"net"`        // Net*
	SignalDbm  int8   `m:"signalDbm"`  // Wi-Fi RSSI or mobile signal, 0 unknown
	SignalBars uint8  `m:"signalBars"` // 0-4, Unknown8 unknown
	DownKbps   uint32 `m:"downKbps"`   // the network's estimate of its downlink
	Battery    uint8  `m:"battery"`    // percent
	BattTemp   int16  `m:"battTemp"`   // 0.1 °C
	Thermal    uint8  `m:"thermal"`    // PowerManager thermal status (0 none .. 6 shutdown)
	CPU        uint16 `m:"cpu"`        // the app's CPU, percent of one core
	JavaMB     uint16 `m:"javaMB"`
	NativeMB   uint16 `m:"nativeMB"`
	GoMB       uint16 `m:"goMB"` // Go heap in use
	RSSMB      uint16 `m:"rssMB"`
	Goroutines uint16 `m:"goroutines"`

	// The call.
	Peers       uint8  `m:"peers"`
	Streams     uint8  `m:"streams"`
	RTTMs       uint16 `m:"rttMs"`       // to the focused stream's provider
	Pair        uint8  `m:"pair"`        // its ICE pair: local*16+remote, Cand*
	DownKbpsAll uint32 `m:"rxKbps"`      // everything we received
	AudioFrames uint16 `m:"audioFrames"` // Opus frames received, all peers
	AudioLost   uint16 `m:"audioLost"`
	AudioFilled uint16 `m:"audioFilled"` // missing frames filled from RED
	AudioPlayed uint16 `m:"audioPlayed"` // frames decoded and played
	Underruns   uint16 `m:"underruns"`   // AudioTrack underruns
	AudioDrop   uint16 `m:"audioDrop"`   // frames dropped: too far behind

	// Per stream (slot 0 focused).
	RxFps     [ViewStreams]uint8  `m:"rxFps"`    // AUs received
	DecFps    [ViewStreams]uint8  `m:"decFps"`   // frames out of the decoder
	RenFps    [ViewStreams]uint8  `m:"renFps"`   // frames shown
	Queue     [ViewStreams]uint8  `m:"queue"`    // AUs waiting for the decoder (max)
	Dropped   [ViewStreams]uint8  `m:"dropped"`  // AUs dropped before decoding
	Late      [ViewStreams]uint8  `m:"late"`     // frames decoded too late to show
	FreezeMs  [ViewStreams]uint16 `m:"freezeMs"` // longest gap between shown frames
	Kbps      [ViewStreams]uint16 `m:"kbps"`
	Height    [ViewStreams]uint16 `m:"height"` // decoded
	Layer     [ViewStreams]uint8  `m:"layer"`  // what we ask for: 0 high, 1 low, 2 off
	Lost      [ViewStreams]uint16 `m:"lost"`   // packets lost for good
	Held      [ViewStreams]uint8  `m:"held"`   // AUs held until a keyframe
	PLIs      [ViewStreams]uint8  `m:"plis"`
	NACKs     [ViewStreams]uint16 `m:"nacks"`    // of the stream's connection
	JitterMs  [ViewStreams]uint16 `m:"jitterMs"` // of the stream's connection
	DecoderMs [ViewStreams]uint16 `m:"decodeMs"` // slowest input-to-output
}

// ViewStreams is how many streams a ViewRecord has room for.
const ViewStreams = 4

// Unknown8 is a byte field's value when not known.
const Unknown8 = 0xff

// ViewRecord.App values.
const (
	AppForeground = iota
	AppBackground
	AppPiP
)

// ViewRecord.Flags bits.
const (
	ViewInCall       = 1 << iota
	ViewReconnecting // signaling is resuming
	ViewE2EE
	ViewCharging
	ViewPowerSave
	ViewMetered
)

// ViewRecord.Net values.
const (
	NetNone = iota
	NetWifi
	NetCellular
	NetEthernet
	NetOther
)

// ICE candidate types in ViewRecord.Pair.
const (
	CandUnknown = iota
	CandHost
	CandSrflx
	CandPrflx
	CandRelay
)
