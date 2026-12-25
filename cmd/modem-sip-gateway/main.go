// Command modem-sip-gateway connects the voice line of a cellular modem to a
// SIP trunk.
package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/alsa"
	"github.com/in-jun/modem-sip-gateway/internal/api"
	"github.com/in-jun/modem-sip-gateway/internal/at"
	"github.com/in-jun/modem-sip-gateway/internal/gateway"
	"github.com/in-jun/modem-sip-gateway/internal/modem"
	"github.com/in-jun/modem-sip-gateway/internal/number"
	"github.com/in-jun/modem-sip-gateway/internal/sip"
)

// rediscover is how often a missing modem is looked for.
const rediscover = 5 * time.Second

type options struct {
	server, transport, username, listen string
	register                            bool
	number, trunkPrefix, mediaAddress   string
	apiListen, webhookURL, mmsc         string
	mediaFrom                           string
	srtp                                bool
	modem                               string
	audioCard                           int
	logLevel                            string
}

// parse reads the options. Each flag's default is the environment variable
// of the same name in upper case with underscores.
func parse(args []string) (*options, error) {
	o := &options{}
	fs := flag.NewFlagSet("modem-sip-gateway", flag.ContinueOnError)
	fs.StringVar(&o.server, "sip-server", "", "SIP server of the trunk, host or host:port (required)")
	fs.StringVar(&o.transport, "sip-transport", "udp", "udp, tcp or tls")
	fs.StringVar(&o.username, "sip-username", "", "user name of the trunk")
	fs.BoolVar(&o.register, "sip-register", false, "register at the server; calls come over that connection with tcp or tls, and over udp from a server that answers a digest challenge")
	fs.StringVar(&o.listen, "sip-listen", "", "address to take SIP requests on, authenticated by digest")
	fs.StringVar(&o.number, "number", "", "phone number of the line, international form (required)")
	fs.StringVar(&o.trunkPrefix, "trunk-prefix", number.DefaultTrunkPrefix, "what the network puts before national numbers")
	fs.StringVar(&o.mmsc, "mmsc", "", "URL of the network's multimedia message centre")
	fs.StringVar(&o.mediaFrom, "media-from", "", "private networks that attachments may be fetched from, as 10.0.0.0/24,fd00:1::/64")
	fs.StringVar(&o.apiListen, "api-listen", "", "address to serve the HTTP interface on")
	fs.StringVar(&o.webhookURL, "webhook-url", "", "URL that events are posted to")
	fs.BoolVar(&o.srtp, "srtp", false, "require media encryption")
	fs.StringVar(&o.mediaAddress, "media-address", "", "address the server sends media to, if not the local one")
	fs.StringVar(&o.modem, "modem", "", "AT command port of the modem, as named in /dev/serial/by-id (required)")
	fs.IntVar(&o.audioCard, "audio-card", -1, "ALSA card of the call audio, if not the modem's own")
	fs.StringVar(&o.logLevel, "log-level", "info", "debug, info, warn or error")
	var err error
	fs.VisitAll(func(f *flag.Flag) {
		name := strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := os.LookupEnv(name); ok && err == nil {
			if e := f.Value.Set(v); e != nil {
				err = fmt.Errorf("%s: %w", name, e)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 { // the flags after it would not be seen
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if o.server == "" || o.number == "" || o.modem == "" {
		return nil, errors.New("-sip-server, -number and -modem are required")
	}
	return o, nil
}

// credential reads a secret from the directory the service manager provides
// (systemd credentials, or container secrets). A missing one is empty.
func credential(name string) (string, error) {
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		dir = "/run/secrets"
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimRight(string(b), "\r\n"), err
}

func main() {
	if err := run(); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "modem-sip-gateway:", err)
		}
		os.Exit(1)
	}
}

func run() error {
	o, err := parse(os.Args[1:])
	if err != nil {
		return err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(o.logLevel)); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	password, err := credential("sip-password")
	if err != nil {
		return err
	}

	// A certificate lets the SIP listener take TLS.
	var serverTLS *tls.Config
	certPEM, err := credential("tls-certificate")
	if err != nil {
		return err
	}
	keyPEM, err := credential("tls-key")
	if err != nil {
		return err
	}
	if certPEM != "" || keyPEM != "" {
		cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
		if err != nil {
			return fmt.Errorf("the credentials tls-certificate and tls-key: %w", err)
		}
		serverTLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	}

	token, err := credential("api-token")
	if err != nil {
		return err
	}
	secret, err := credential("webhook-secret")
	if err != nil {
		return err
	}
	if o.apiListen != "" && token == "" {
		return errors.New("-api-listen needs the credential api-token")
	}
	if o.webhookURL != "" && secret == "" {
		return errors.New("-webhook-url needs the credential webhook-secret")
	}
	// The secret is base64, as Standard Webhooks writes it.
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return fmt.Errorf("the credential webhook-secret is not base64: %w", err)
	}

	var card atomic.Int32
	var server *api.Server
	cfg := gateway.Config{
		Number:       o.number,
		TrunkPrefix:  o.trunkPrefix,
		MMSC:         o.mmsc,
		SRTP:         o.srtp,
		MediaAddress: o.mediaAddress,
		Logger:       log,
		OpenAudio: func() (gateway.Audio, gateway.Audio, error) {
			n := int(card.Load())
			capture, err := alsa.Open(n, true, 8000)
			if err != nil {
				return nil, nil, err
			}
			playback, err := alsa.Open(n, false, 8000)
			if err != nil {
				capture.Close()
				return nil, nil, err
			}
			return capture, playback, nil
		},
	}
	for _, network := range strings.FieldsFunc(o.mediaFrom, func(r rune) bool { return r == ',' }) {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(network))
		if err != nil {
			return fmt.Errorf("-media-from: %w", err)
		}
		api.FetchFrom = append(api.FetchFrom, prefix.Masked())
	}
	if o.apiListen != "" || o.webhookURL != "" {
		// systemd names the directory of a unit with StateDirectory here.
		if server, err = api.New(o.number, token, o.webhookURL, key, os.Getenv("STATE_DIRECTORY"), log); err != nil {
			return err
		}
		defer server.Close()
		cfg.OnCall, cfg.Report = server.OnCall, server.Report
		if o.webhookURL != "" {
			cfg.Deliver = server.Deliver
		}
	}
	gw, err := gateway.New(cfg, sip.Config{
		Transport: o.transport,
		Server:    o.server,
		Username:  o.username,
		Password:  password,
		Register:  o.register,
		Listen:    o.listen,
		ServerTLS: serverTLS,
		UserAgent: "modem-sip-gateway",
	})
	if err != nil {
		return err
	}
	if err := gw.Start(); err != nil {
		return err
	}
	defer gw.Close()
	if o.apiListen != "" {
		listener, err := net.Listen("tcp", o.apiListen)
		if err != nil {
			return err
		}
		httpServer := &http.Server{Handler: server.Handler(gw), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
		go httpServer.Serve(listener)
		defer httpServer.Close()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var silent modem.Silence
	for ctx.Err() == nil {
		dev, answered, err := serve(ctx, gw, o.modem, o.audioCard, &card, log)
		if ctx.Err() != nil {
			break
		}
		log.Warn("modem unavailable", "error", err.Error())
		switch {
		case answered:
			silent = modem.Silence{}
		case errors.Is(err, at.ErrTimeout):
			// The modem is there and does not answer.
			for restart := silent.Another(); restart; {
				name, err := modem.Restart(ctx, modem.Quectel, dev, silent.Way())
				if errors.Is(err, modem.ErrNoWay) {
					silent.Over()
					break
				}
				if err == nil {
					log.Warn("the modem did not answer and was restarted", "way", name)
					break
				}
				log.Warn("the modem did not answer and could not be restarted", "way", name, "error", err.Error())
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(rediscover):
		}
	}
	return nil
}

// serve opens the modem at tty and handles its calls until it fails. It
// returns where the modem is and whether it answered.
func serve(ctx context.Context, gw *gateway.Gateway, tty string, audioCard int, card *atomic.Int32, log *slog.Logger) (dev modem.Device, answered bool, err error) {
	dev, err = modem.Locate("/sys", tty)
	if err != nil {
		return dev, false, err
	}
	usbAudio := audioCard < 0
	if usbAudio {
		if dev.Card < 0 {
			return dev, false, errors.New("the modem has no audio interface; name a card with -audio-card")
		}
		audioCard = dev.Card
	}
	card.Store(int32(audioCard))
	port, err := at.OpenSerial(dev.TTY)
	if err != nil {
		return dev, false, err
	}
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	m, err := modem.Open(openCtx, port, modem.Quectel, usbAudio, func(sent bool, line string) {
		log.Debug("at", "sent", sent, "line", line)
	})
	cancel()
	if err != nil {
		return dev, false, err
	}
	defer m.Close()
	log.Info("modem ready", "port", dev.TTY, "audio_card", audioCard, "imei", m.IMEI)
	return dev, true, gw.Serve(ctx, m)
}
