// Package modem drives a cellular modem's voice calls and text messages
// through AT commands (3GPP TS 27.007 and TS 27.005). What differs between
// modem models is kept in Profile.
package modem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
)

// Profile holds what is specific to a modem model.
type Profile struct {
	// USBID is the USB vendor:product ID, and ATInterface the number of the
	// USB interface that carries AT commands.
	USBID       string
	ATInterface int
	// Init is sent, in order, after the commands every modem gets.
	Init []string
	// USBAudioInit is sent after Init, and VoiceOn before a call is answered
	// or dialed, when the call audio is taken from the modem's own USB
	// audio interface.
	USBAudioInit []string
	VoiceOn      []string
	// URCs are the prefixes of the model's own unsolicited result codes.
	URCs []string
	// CallURCs are the unsolicited result codes that mean the list of calls
	// may have changed.
	CallURCs []string
	// CallsUnknown are the results with which the model answers "+CLCC"
	// when it cannot tell its calls for the moment.
	CallsUnknown []string
	// Restart restarts a modem that does not answer commands, in the
	// model's own way, which RestartName names; nil if it has none.
	Restart     func(dev Device) error
	RestartName string
	// DataOff takes down the data connection that HTTP brought up.
	DataOff string
	// HTTP makes a request over the modem's own data connection. method is
	// GET or POST; contentType and body are for POST.
	HTTP func(ctx context.Context, m *Modem, method, url, contentType string, body []byte) ([]byte, error)
	// Cause reads the cause with which the network released the last
	// call out of the answer to "+CEER", whose form 3GPP TS 27.007 leaves
	// to the maker: a cause of ITU-T Q.850, or 0 if the answer has none.
	Cause func(report string) int
}

// Profiles are the models that are known.
var Profiles = []Profile{Quectel}

// Quectel is the profile of the Quectel EC2x/EG2x family. "^DSCI" tells
// that the state of a call changed, which is then read with "+CLCC" (3GPP
// TS 27.007 section 7.18) as it always is: the notification only says when
// to ask. "+QPCMV=1,2" routes voice to the USB audio interface.
var Quectel = Profile{
	USBID:       "2c7c:0125",
	ATInterface: 2,
	Init:        []string{"AT^DSCI=1"},
	// The gains are in units of 1/8192: digital audio passes unchanged. The
	// defaults amplify for an analog handset.
	USBAudioInit: []string{"AT+QMIC=8192,8192", "AT+QRXGAIN=8192"},
	VoiceOn:      []string{"AT+QPCMV=1,2"},
	URCs:         []string{"+QIND:", "+QUSIM:", "+QHTTPGET:", "+QHTTPPOST:", "+QHTTPREAD:", "+QIURC:", "RDY", "POWERED DOWN"},
	CallURCs:     []string{"^DSCI:"},
	// "unknown" (3GPP TS 27.007 section 9.2), while a call is ending.
	CallsUnknown: []string{"+CME ERROR: 100"},
	Restart:      quectelRestart,
	RestartName:  "QMI reset",
	DataOff:      "AT+QIDEACT=1",
	HTTP:         quectelHTTP,
	Cause:        quectelCause,
}

// The unsolicited result codes of the standards.
var standardURCs = []string{"RING", "+CRING:", "+CLIP:", "+CCWA:", "NO CARRIER", "BUSY", "NO ANSWER", "NO DIALTONE",
	"+CMTI:", "+CDSI:", "+CMT:", "+CDS:", "+CBM:", "+CREG:", "+CGREG:", "+CEREG:", "+CUSD:", "+CSSI:", "+CSSU:", "+CGEV:", "+CFUN:", "+CPIN:"}

// EventKind says what happened at the modem.
type EventKind int

const (
	// CallsChanged means the list of calls should be read again.
	CallsChanged EventKind = iota
	// MessageStored means a message arrived in storage.
	MessageStored
	// StatusReported means the report on a sent message arrived.
	StatusReported
)

// Event is something the modem reported unasked.
type Event struct {
	Kind EventKind
	PDU  string // StatusReported: the report
}

// CallState is the state of a call as "+CLCC" reports it.
type CallState int

const (
	Active CallState = iota
	Held
	Dialing
	Alerting
	Incoming
	Waiting
)

// Call is one voice call the modem knows of.
type Call struct {
	Index    int
	Outgoing bool
	State    CallState
	Number   string // as the network gave it; "+" marks an international number
}

// Modem is an open modem.
type Modem struct {
	at      *at.Conn
	profile Profile
	events  chan Event

	mu      sync.Mutex
	waiting map[string]chan string // by unsolicited result code prefix
	dataOff *time.Timer            // takes the data connection down
	queue   []Event                // not handed to the reader yet
	queued  chan struct{}          // tells that there are such
	// report says the line that comes next is a status report: read and
	// written by the one that reads the port.
	report bool
	// IMEI identifies the device.
	IMEI string
}

// Open initializes the modem behind port. usbAudio says the call audio is
// taken from the modem's own USB audio interface; otherwise it leaves the
// modem through its analog or digital audio pins. trace, if not nil, is
// called with every line sent and received.
func Open(ctx context.Context, port io.ReadWriteCloser, profile Profile, usbAudio bool, trace func(sent bool, line string)) (*Modem, error) {
	if !usbAudio {
		profile.USBAudioInit, profile.VoiceOn = nil, nil
	}
	m := &Modem{profile: profile, events: make(chan Event), queued: make(chan struct{}, 1), waiting: map[string]chan string{}}
	m.at = at.New(port, m.isURC, m.onURC)
	go m.hand()
	m.at.Trace = trace
	m.at.Start()
	if err := m.init(ctx); err != nil {
		m.at.Close()
		return nil, err
	}
	return m, nil
}

// Close closes the port.
func (m *Modem) Close() {
	m.mu.Lock()
	if m.dataOff != nil {
		m.dataOff.Stop()
	}
	m.mu.Unlock()
	m.at.Close()
}

// Events delivers what the modem reports unasked.
func (m *Modem) Events() <-chan Event { return m.events }

func hasAnyPrefix(line string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

func (m *Modem) isURC(line string) bool {
	return m.report || hasAnyPrefix(line, standardURCs) || hasAnyPrefix(line, m.profile.URCs) || hasAnyPrefix(line, m.profile.CallURCs)
}

// emit queues an event for whoever reads them, which never waits for that
// reader. That calls may have changed, or a message may be stored, is told
// once however often it happened since it was read.
func (m *Modem) emit(e Event) {
	m.mu.Lock()
	if e.Kind == StatusReported || !slices.Contains(m.queue, e) {
		m.queue = append(m.queue, e)
	}
	m.mu.Unlock()
	select {
	case m.queued <- struct{}{}:
	default:
	}
}

// hand gives the queued events to their reader, in order.
func (m *Modem) hand() {
	for {
		select {
		case <-m.queued:
		case <-m.at.Closed():
			return
		}
		for {
			m.mu.Lock()
			if len(m.queue) == 0 {
				m.mu.Unlock()
				break
			}
			e := m.queue[0]
			m.queue = m.queue[1:]
			m.mu.Unlock()
			select {
			case m.events <- e:
			case <-m.at.Closed():
				return
			}
		}
	}
}

// await returns a channel that gets the next unsolicited result code with
// the given prefix, and a function that stops waiting for it.
func (m *Modem) await(prefix string) (<-chan string, func()) {
	ch := make(chan string, 1)
	m.mu.Lock()
	m.waiting[prefix] = ch
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.waiting, prefix)
		m.mu.Unlock()
	}
}

func (m *Modem) onURC(line string) {
	m.mu.Lock()
	for prefix, ch := range m.waiting {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			delete(m.waiting, prefix)
			ch <- strings.TrimSpace(rest)
		}
	}
	m.mu.Unlock()
	switch {
	case m.report:
		m.report = false
		m.emit(Event{Kind: StatusReported, PDU: line})
	case strings.HasPrefix(line, "+CDS:"):
		// "+CDS: <length>", and the report on the line after it (3GPP TS
		// 27.005 section 3.4.1).
		m.report = true
	case strings.HasPrefix(line, "+CMTI:"):
		m.emit(Event{Kind: MessageStored})
	case line == "RING", strings.HasPrefix(line, "+CRING:"), strings.HasPrefix(line, "+CCWA:"),
		line == "NO CARRIER", line == "BUSY", line == "NO ANSWER", hasAnyPrefix(line, m.profile.CallURCs):
		m.emit(Event{Kind: CallsChanged})
	}
}

func (m *Modem) init(ctx context.Context) error {
	steps := append([]string{
		"AT+CMGF=0",              // messages in PDU mode
		`AT+CPMS="SM","SM","SM"`, // message storage on the SIM
		"AT+CNMI=2,1,0,1,0",      // tell of each stored message, and hand each status report over
	}, m.profile.Init...)
	steps = append(steps, m.profile.USBAudioInit...)
	run := func(steps ...string) error {
		for _, cmd := range steps {
			if err := m.at.Run(ctx, cmd); err != nil {
				return fmt.Errorf("modem: init: %w", err)
			}
		}
		return nil
	}
	if err := run("ATE0", "AT+CMEE=1"); err != nil {
		return err
	}
	lines, err := m.at.Do(ctx, at.Command{Text: "AT+CGSN"})
	if err != nil {
		return fmt.Errorf("modem: cannot read the IMEI: %w", err)
	}
	if len(lines) == 0 {
		return errors.New("modem: the answer has no IMEI")
	}
	m.IMEI = strings.TrimSpace(lines[0])
	pin, err := m.at.Query(ctx, "AT+CPIN?", "+CPIN:")
	if err != nil {
		return fmt.Errorf("modem: SIM: %w", err)
	}
	if len(pin) == 0 || pin[0] != "READY" {
		return fmt.Errorf("modem: SIM is not ready: %v", pin)
	}
	// The modem may keep some of these settings, so none is made before it is
	// known to be of use: without a SIM it is opened again and again.
	return run(steps...)
}

// Status is where the modem stands with the network.
type Status struct {
	Registered bool
	Roaming    bool
	Operator   string // as the network names itself; empty if not registered
	Technology string // the access technology, as 3GPP TS 27.007 names it
	Signal     int    // received signal strength in dBm; 0 if not known
}

// The access technologies of "+COPS" (3GPP TS 27.007 section 7.3).
var technologies = map[string]string{
	"0": "GSM", "1": "GSM Compact", "2": "UTRAN", "3": "GSM with EGPRS", "4": "UTRAN with HSDPA", "5": "UTRAN with HSUPA",
	"6": "UTRAN with HSDPA and HSUPA", "7": "E-UTRAN", "8": "EC-GSM-IoT", "9": "E-UTRAN (NB-S1 mode)", "10": "E-UTRA connected to a 5GCN",
	"11": "NR connected to a 5GCN", "12": "NG-RAN", "13": "E-UTRA-NR dual connectivity",
}

// Status asks the modem where it stands with the network.
func (m *Modem) Status(ctx context.Context) (Status, error) {
	var s Status
	// "+CREG: <n>,<stat>": registered at home is 1, or 9 where falling
	// back to another network for calls is not preferred; roaming is 5, or 10.
	lines, err := m.at.Query(ctx, "AT+CREG?", "+CREG:")
	if err != nil {
		return s, err
	}
	if len(lines) > 0 {
		if f := at.Fields(lines[0]); len(f) >= 2 {
			s.Roaming = f[1] == "5" || f[1] == "10"
			s.Registered = s.Roaming || f[1] == "1" || f[1] == "9"
		}
	}
	// "+COPS: <mode>[,<format>,<oper>[,<AcT>]]"
	if lines, err = m.at.Query(ctx, "AT+COPS?", "+COPS:"); err != nil {
		return s, err
	}
	if len(lines) > 0 {
		if f := at.Fields(lines[0]); len(f) >= 3 {
			s.Operator = f[2]
			if len(f) >= 4 {
				s.Technology = technologies[f[3]]
			}
		}
	}
	// "+CSQ: <rssi>,<ber>": 0 to 31 in steps of 2 dBm from -113; 99 is
	// not known (section 8.5).
	if lines, err = m.at.Query(ctx, "AT+CSQ", "+CSQ:"); err != nil {
		return s, err
	}
	if len(lines) > 0 {
		if f := at.Fields(lines[0]); len(f) >= 1 {
			if rssi, err := strconv.Atoi(f[0]); err == nil && rssi >= 0 && rssi <= 31 {
				s.Signal = -113 + 2*rssi
			}
		}
	}
	return s, nil
}

// Cause asks the modem why the network released the last call: a cause of
// ITU-T Q.850, or 0 if the modem does not tell.
func (m *Modem) Cause(ctx context.Context) (int, error) {
	if m.profile.Cause == nil {
		return 0, nil
	}
	lines, err := m.at.Query(ctx, "AT+CEER", "+CEER:")
	if err != nil || len(lines) == 0 {
		return 0, err
	}
	return m.profile.Cause(lines[0]), nil
}

// ErrCallsUnknown means the modem cannot tell its calls for the moment.
var ErrCallsUnknown = errors.New("modem: the calls are not known for the moment")

// Calls lists the voice calls.
func (m *Modem) Calls(ctx context.Context) ([]Call, error) {
	lines, err := m.at.Query(ctx, "AT+CLCC", "+CLCC:")
	var refused *at.Error
	if errors.As(err, &refused) && slices.Contains(m.profile.CallsUnknown, refused.Result) {
		return nil, ErrCallsUnknown
	}
	if err != nil {
		return nil, err
	}
	var calls []Call
	for _, l := range lines {
		if c, ok := parseCLCC(l); ok {
			calls = append(calls, c)
		}
	}
	return calls, nil
}

// parseCLCC parses "<idx>,<dir>,<stat>,<mode>,<mpty>[,<number>,<type>]" and
// keeps voice calls only.
func parseCLCC(s string) (Call, bool) {
	f := at.Fields(s)
	if len(f) < 5 || f[3] != "0" {
		return Call{}, false
	}
	idx, err1 := strconv.Atoi(f[0])
	stat, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil || stat < int(Active) || stat > int(Waiting) {
		return Call{}, false
	}
	c := Call{Index: idx, Outgoing: f[1] == "0", State: CallState(stat)}
	if len(f) >= 7 {
		c.Number = f[5]
		// Type 145 is an international number, which is written with "+".
		if f[6] == "145" && c.Number != "" && !strings.HasPrefix(c.Number, "+") {
			c.Number = "+" + c.Number
		}
	}
	return c, true
}

func (m *Modem) voiceOn(ctx context.Context) error {
	for _, cmd := range m.profile.VoiceOn {
		if err := m.at.Run(ctx, cmd); err != nil {
			return err
		}
	}
	return nil
}

const (
	// networkWait is how long a command that needs the network's part in a
	// call may take, and submitWait one that hands it a message.
	networkWait = 90 * time.Second
	submitWait  = 120 * time.Second
)

// Answer accepts the incoming call.
func (m *Modem) Answer(ctx context.Context) error {
	if err := m.voiceOn(ctx); err != nil {
		return err
	}
	_, err := m.at.Do(ctx, at.Command{Text: "ATA", Timeout: networkWait})
	return err
}

// ValidNumber reports whether s is a string the D command dials (3GPP TS
// 27.007): digits, "*", "#" and the letters A to C, with an optional
// leading "+". Nothing else, so that nothing in it is taken as a modifier
// or as another command.
func ValidNumber(s string) bool {
	s = strings.TrimPrefix(s, "+")
	if s == "" || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && c != '*' && c != '#' && (c < 'A' || c > 'C') {
			return false
		}
	}
	return true
}

// Dial starts a voice call. It returns once the modem has accepted the
// request; Calls shows how the call proceeds.
func (m *Modem) Dial(ctx context.Context, number string) error {
	if !ValidNumber(number) {
		return fmt.Errorf("modem: %q cannot be dialed", number)
	}
	if err := m.voiceOn(ctx); err != nil {
		return err
	}
	_, err := m.at.Do(ctx, at.Command{Text: "ATD" + number + ";", Timeout: 30 * time.Second})
	return err
}

// Hangup ends every call.
func (m *Modem) Hangup(ctx context.Context) error {
	_, err := m.at.Do(ctx, at.Command{Text: "AT+CHUP", Timeout: networkWait})
	return err
}

// SendTone sends one DTMF digit to the far end.
func (m *Modem) SendTone(ctx context.Context, digit byte) error {
	if !strings.ContainsRune("0123456789*#ABCD", rune(digit)) {
		return fmt.Errorf("modem: %q is not a DTMF digit", digit)
	}
	// What is keyed in may be a secret.
	_, err := m.at.Do(ctx, at.Command{Text: "AT+VTS=" + string(digit), Timeout: 10 * time.Second, Private: true})
	return err
}

// Message is a short message in the modem's storage, as a PDU in
// hexadecimal.
type Message struct {
	Index int
	PDU   string
}

// Messages lists the received messages in storage, status reports among
// them. What else is stored there, sent or to send, is not for here.
func (m *Modem) Messages(ctx context.Context) ([]Message, error) {
	// Status 4 is "all" in PDU mode: one listing, of which the received are
	// taken, unread (0) and read (1) (3GPP TS 27.005 section 3.1).
	lines, err := m.at.Do(ctx, at.Command{Text: "AT+CMGL=4", Prefix: "+CMGL:", Timeout: 30 * time.Second, Private: true})
	if err != nil {
		return nil, err
	}
	var out []Message
	for i := 0; i+1 < len(lines); i++ {
		rest, ok := strings.CutPrefix(lines[i], "+CMGL:")
		if !ok {
			continue
		}
		f := at.Fields(rest)
		idx, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		i++
		if len(f) > 1 && (f[1] == "0" || f[1] == "1") {
			out = append(out, Message{Index: idx, PDU: lines[i]})
		}
	}
	return out, nil
}

// DeleteMessage removes a stored message.
func (m *Modem) DeleteMessage(ctx context.Context, index int) error {
	return m.at.Run(ctx, "AT+CMGD="+strconv.Itoa(index))
}

// SendMessage hands one PDU of length octets to the network and returns the
// message reference it was given.
func (m *Modem) SendMessage(ctx context.Context, pdu string, length int) (int, error) {
	lines, err := m.at.Do(ctx, at.Command{Text: "AT+CMGS=" + strconv.Itoa(length), Prefix: "+CMGS:",
		Data: []byte(pdu + "\x1a"), Timeout: submitWait})
	if err != nil {
		return 0, err
	}
	for _, l := range lines {
		if rest, ok := strings.CutPrefix(l, "+CMGS:"); ok {
			return strconv.Atoi(at.Fields(rest)[0])
		}
	}
	return 0, errors.New("modem: no message reference in the answer to AT+CMGS")
}

// ErrNoHTTP means the modem cannot make HTTP requests.
var ErrNoHTTP = errors.New("modem: no HTTP client")

// dataLinger is how long the data connection stays up after a request, for
// one that follows it, such as the acknowledgement of what was fetched.
var dataLinger = 5 * time.Second

// request makes an HTTP request over the modem's own data connection, which
// is taken down again once no request has been made for a while: it is up
// for the requests only.
func (m *Modem) request(ctx context.Context, method, url, contentType string, body []byte) ([]byte, error) {
	if m.profile.HTTP == nil {
		return nil, ErrNoHTTP
	}
	m.mu.Lock()
	if m.dataOff != nil {
		m.dataOff.Stop()
	}
	m.mu.Unlock()
	defer func() {
		if m.profile.DataOff == "" {
			return
		}
		m.mu.Lock()
		m.dataOff = time.AfterFunc(dataLinger, func() {
			ctx, cancel := context.WithTimeout(context.Background(), dataOffWait)
			defer cancel()
			m.at.Do(ctx, at.Command{Text: m.profile.DataOff, Timeout: dataOffWait})
		})
		m.mu.Unlock()
	}()
	return m.profile.HTTP(ctx, m, method, url, contentType, body)
}

// dataOffWait is how long the modem is given to take the connection down.
const dataOffWait = 40 * time.Second

// Get fetches a URL over the modem's own data connection.
func (m *Modem) Get(ctx context.Context, url string) ([]byte, error) {
	return m.request(ctx, "GET", url, "", nil)
}

// Post sends body to a URL over the modem's own data connection and returns
// the response body.
func (m *Modem) Post(ctx context.Context, url, contentType string, body []byte) ([]byte, error) {
	return m.request(ctx, "POST", url, contentType, body)
}
