# modem-sip-gateway

Connects the phone line of a USB cellular modem to a SIP trunk: calls both ways with audio and DTMF, texts and multimedia messages over an HTTP interface with webhooks.

Needs Linux and a Quectel LTE module that provides call audio over USB. One static binary, Go standard library only.

## Build

```sh
go build ./cmd/modem-sip-gateway
```

## Run

```sh
modem-sip-gateway -sip-server sip.example.com -sip-transport tls -sip-register \
    -sip-username line1 -number +821012345678 \
    -modem /dev/serial/by-id/usb-Quectel_EG25-G_0123456789ABCDEF-if02-port0 \
    -api-listen 127.0.0.1:8080 -webhook-url http://127.0.0.1:9000/events
```

`modem-sip-gateway -h` lists the flags. Each can also be given as an environment variable: `-sip-server` is `SIP_SERVER`. [deploy/](deploy/) has a systemd unit and udev rules.

Secrets are files in systemd's `CREDENTIALS_DIRECTORY`, or in `/run/secrets`.

| File | Meaning |
| --- | --- |
| `sip-password` | Password of the trunk. |
| `api-token` | Bearer token of the HTTP interface. |
| `webhook-secret` | Key that signs webhook requests, in base64. |
| `tls-certificate`, `tls-key` | Certificate and key, in PEM, for `-sip-listen` over TLS. |

## HTTP interface

Requests carry `Authorization: Bearer <api-token>`. Numbers are in international form (`+821012345678`).

| Request | Does |
| --- | --- |
| `GET /v1/line` | Tells where the modem and the trunk stand. |
| `GET /v1/calls`, `GET /v1/calls/{id}` | Lists calls or shows one. |
| `GET /v1/messages`, `GET /v1/messages/{id}` | Lists messages or shows one. |
| `POST /v1/messages` `{"to","text"}` | Sends a text. |
| `POST /v1/messages` `{"to","text","subject","media_urls"}` | Sends a multimedia message. |
| `POST /v1/messages` `{…,"delivery_report":true}` | Also asks the network for a delivery report. |

```sh
curl -H "Authorization: Bearer $(cat api-token)" -H 'Content-Type: application/json' \
    -d '{"to":"+821012345678","text":"hello"}' http://127.0.0.1:8080/v1/messages
```

A `POST` may carry an `Idempotency-Key` header: a repeat gets the first answer and sends nothing, but a refused request may be tried again with its key. Events are posted to the webhook, signed as [Standard Webhooks](https://www.standardwebhooks.com/) describes: `call.initiated`, `call.ringing`, `call.answered`, `call.hangup`, `message.sent`, `message.delivered`, `message.failed`, `message.received`.

## Limits

- One modem and one call at a time.
- Audio is G.711 at 8 kHz. No early media, hold or transfer.
- With `-sip-register` over UDP the server has to answer a digest challenge for its calls to be taken. Over TCP and TLS it does not.
- The HTTP interface is plain HTTP, for a private network or a TLS proxy.
- Calls and messages are kept in memory, the last thousand of each. A message that is still queued when the service stops is reported as failed.
- The modem is set to messages in PDU mode on the SIM and to unchanged audio levels. Some modems keep these settings.
- Receiving multimedia messages needs the webhook, and sending them `-mmsc`. Without a webhook, received texts go to the trunk as SIP `MESSAGE`.

## Test

```sh
go test ./...
```
