# Deploy

```
install -m 755 modem-sip-gateway /usr/local/bin/
install -m 644 60-modem-sip-gateway.rules /etc/udev/rules.d/
install -d -m 700 /etc/modem-sip-gateway
install -m 600 env /etc/modem-sip-gateway/env          # then edit it
install -m 600 /dev/stdin /etc/modem-sip-gateway/sip-password
install -m 644 modem-sip-gateway.service /etc/systemd/system/
udevadm control --reload && udevadm trigger
systemctl enable --now modem-sip-gateway
```

Add a `LoadCredential=` line to the unit for each further secret
(`api-token`, `webhook-secret`).

The modem must present its USB audio interface, which is a setting kept in
the modem; the module's manual tells how to turn it on.
