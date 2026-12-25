package modem

import (
	"context"
	"errors"
	"fmt"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
)

const (
	// quectelHTTPWait is how long the modem is given for each step of a
	// request, in seconds.
	quectelHTTPWait = 80
	// quectelMaxBody bounds a response body.
	quectelMaxBody = 8 << 20
)

// quectelCause reads "<kind>,<cause>": kind 1 is a cause the network gave
// for a call, and anything else, such as 0 for a call ended on this side,
// is none.
func quectelCause(report string) int {
	f := at.Fields(report)
	if len(f) != 2 || f[0] != "1" {
		return 0
	}
	cause, err := strconv.Atoi(f[1])
	if err != nil || cause < 1 || cause > 127 {
		return 0
	}
	return cause
}

// quectelHTTP makes an HTTP request with the modem's "+QHTTP" commands over
// packet data context 1.
func quectelHTTP(ctx context.Context, m *Modem, method, url, contentType string, body []byte) ([]byte, error) {
	u, err := neturl.Parse(url)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("modem: bad URL %q", url)
	}
	active, err := m.at.Query(ctx, "AT+QIACT?", "+QIACT:")
	if err != nil {
		return nil, err
	}
	up := false
	for _, l := range active {
		up = up || strings.HasPrefix(l, "1,")
	}
	if !up {
		if _, err := m.at.Do(ctx, at.Command{Text: "AT+QIACT=1", Timeout: 150 * time.Second}); err != nil {
			return nil, fmt.Errorf("modem: cannot bring the data connection up: %w", err)
		}
	}
	// With the request header on, the modem sends what it is given as the
	// whole request, which is what lets a POST carry any content type.
	requestHeader := "0"
	if method == "POST" {
		requestHeader = "1"
	}
	for _, cmd := range []string{`AT+QHTTPCFG="contextid",1`, `AT+QHTTPCFG="responseheader",0`, `AT+QHTTPCFG="requestheader",` + requestHeader} {
		if err := m.at.Run(ctx, cmd); err != nil {
			return nil, err
		}
	}
	wait := strconv.Itoa(quectelHTTPWait)
	step := time.Duration(quectelHTTPWait+10) * time.Second
	if _, err := m.at.Do(ctx, at.Command{Text: "AT+QHTTPURL=" + strconv.Itoa(len(url)) + "," + wait, Data: []byte(url), Timeout: step}); err != nil {
		return nil, err
	}
	// The outcome of the request comes as an unsolicited result code after
	// the command itself has been accepted.
	urc := "+QHTTP" + method + ":"
	outcome, stop := m.await(urc)
	defer stop()
	cmd := at.Command{Text: "AT+QHTTPGET=" + wait, Timeout: step}
	if method == "POST" {
		request := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", u.RequestURI(), u.Host, contentType, len(body))
		data := append([]byte(request), body...)
		cmd = at.Command{Text: "AT+QHTTPPOST=" + strconv.Itoa(len(data)) + "," + wait + "," + wait, Data: data, Timeout: 2 * step}
	}
	if _, err := m.at.Do(ctx, cmd); err != nil {
		return nil, err
	}
	var result []string
	select {
	case line := <-outcome:
		result = at.Fields(line)
	case <-time.After(step):
		return nil, fmt.Errorf("modem: no outcome of the HTTP request")
	case <-m.at.Closed():
		return nil, at.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// "<err>[,<status>[,<content length>]]"
	if len(result) == 0 {
		return nil, errors.New("modem: empty outcome of the HTTP request")
	}
	if result[0] != "0" {
		return nil, fmt.Errorf("modem: HTTP request failed with error %s", result[0])
	}
	if len(result) < 2 || !strings.HasPrefix(result[1], "2") {
		return nil, fmt.Errorf("modem: HTTP status %s", strings.Join(result[1:], ","))
	}
	if len(result) < 3 {
		return nil, fmt.Errorf("modem: the HTTP response has no content length")
	}
	length, err := strconv.Atoi(result[2])
	if err != nil || length < 0 || length > quectelMaxBody {
		return nil, fmt.Errorf("modem: HTTP content length %s", result[2])
	}
	if length == 0 {
		return nil, nil
	}
	_, data, err := m.at.DoBinary(ctx, at.Command{Text: "AT+QHTTPREAD=" + wait, Binary: length, Timeout: step})
	return data, err
}
