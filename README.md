# Hostrecord

**Hostrecord** keeps a DNS name in [AWS Route 53](https://aws.amazon.com/route53/) in sync with the IP addresses of a network interface. It is a small daemon for OpenWrt and Turris routers with a dynamic public address: when the WAN address changes, the A and AAAA records follow within seconds.

## Features

- **Event driven**: listens for kernel address changes (rtnetlink), no polling of the interface and no "what is my IP" web service.
- **Both families**: IPv4 becomes an `A` record and IPv6 an `AAAA` record. Choose dual stack, IPv4 only or IPv6 only.
- **Existing addresses are published at startup**, and the daemon resynchronises itself after kernel buffer overflows and when the interface disappears and returns (pppoe, wan restarts).
- **Waits for its interface**: if the interface does not exist yet, it keeps waiting instead of exiting.
- **Skips what is not useful**: IPv6 link-local, loopback, multicast and unspecified addresses, and IPv6 addresses still in duplicate address detection.
- **Retries until it works**: Route 53 errors and a wrong router clock at boot (no RTC) are retried with capped exponential backoff, it does not give up after a few attempts.
- **One static binary**: pure Go, no libraries on the router besides the CA certificates. Builds for amd64, arm64, armv7 and mipsle.

## Usage

```bash
HOSTRECORD_IF=eth2 \
HOSTRECORD_DNS_ZONE=Z000ABCDEFABCD \
HOSTRECORD_DNS_NAME=home.example.com \
HOSTRECORD_AWS_KEY=AKIA... HOSTRECORD_AWS_SECRET=... \
go run .
```

Linux only: rtnetlink does not exist elsewhere. The code builds and its platform neutral tests run on macOS, but `hostrecord` exits with an error there.

`hostrecord -version` prints the version.

Environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `HOSTRECORD_IF` | required | Interface to watch, for example `eth2` or `pppoe-wan` |
| `HOSTRECORD_STACK` | `0` | `0` dual stack (A and AAAA), `1` IPv4 only (A), `2` IPv6 only (AAAA) |
| `HOSTRECORD_DNS_ZONE` | required | Route 53 hosted zone ID |
| `HOSTRECORD_DNS_NAME` | required | Fully qualified record name, for example `home.example.com` |
| `HOSTRECORD_DNS_TTL` | `60` | TTL of the records in seconds, greater than 0 |
| `HOSTRECORD_IPV6_TEMPORARY` | `0` | `1` also publishes IPv6 temporary (privacy) addresses. Accepts `0`/`1`, `true`/`false`, `yes`/`no`, `on`/`off` |
| `HOSTRECORD_AWS_KEY` | | AWS access key ID. If unset, the AWS default credential chain is used |
| `HOSTRECORD_AWS_SECRET` | | AWS secret access key, required when the key is set |

Empty values count as unset. Route 53 is a global service, requests are signed for `us-east-1`.

## Go version

Hostrecord builds with Go 1.23 or newer, so it can be packaged for OpenWrt 24.10 and Turris OS, which ship Go 1.23, and for later releases with newer Go. The AWS SDK versions in `go.mod` are pinned on purpose: newer releases require Go 1.24. Do not run `go get -u`, and keep the `go` line at 1.23. CI builds and tests with Go 1.23 to enforce this.

Packages for the Turris Omnia and Turris MOX come from the package feed ([kixorz/openwrt-feed](https://github.com/kixorz/openwrt-feed)), see below. The release binaries are built for their CPU types (armv7 and arm64).

## Installation on OpenWrt and Turris

### 1. AWS access (once)

Hostrecord needs an IAM user that may change records in one hosted zone and nothing else.

1. Find the **Zone ID** of your domain in the Route 53 console (hosted zones).
2. Create the user and its access key with the CloudFormation template in [`deploy/cloudformation/stack.yaml`](deploy/cloudformation/stack.yaml), in the console or with the AWS CLI:

   ```bash
   aws cloudformation create-stack --stack-name hostrecord \
       --template-body file://deploy/cloudformation/stack.yaml \
       --parameters ParameterKey=HostedZoneId,ParameterValue=<YOUR_ZONE_ID> \
       --capabilities CAPABILITY_IAM
   aws cloudformation wait stack-create-complete --stack-name hostrecord
   aws cloudformation describe-stacks --stack-name hostrecord --query 'Stacks[0].Outputs'
   ```

3. The outputs `AwsKey` and `AwsSecret` are the credentials for the router.

The policy allows `route53:ChangeResourceRecordSets` and `route53:ListResourceRecordSets` on that hosted zone only. The second one is how Hostrecord deletes a record set exactly as Route 53 has stored it.

CloudFormation outputs cannot be hidden (`NoEcho` only exists for parameters), so anyone who may read the stack can read the secret key. Restrict that, and rotate the key (create a new one, delete the old one) if it may have leaked.

### 2. Install the program

**From a release binary.** Find the CPU of the router with `uname -m` and download the matching file from the releases page:

| `uname -m` | Examples | File |
|------------|----------|------|
| `armv7l` | Turris Omnia | `hostrecord-linux-armv7` |
| `aarch64` | Turris MOX, Turris Shield | `hostrecord-linux-arm64` |
| `mips` (little endian, `mipsel`) | many OpenWrt routers | `hostrecord-linux-mipsle-softfloat` |
| `x86_64` | x86 boxes | `hostrecord-linux-amd64` |

```sh
# on the router
apk update && apk add ca-bundle          # HTTPS to AWS needs the root certificates (opkg install on releases before 25.12)
# copy the file to the router (scp), then:
chmod +x /tmp/hostrecord-linux-armv7
mv /tmp/hostrecord-linux-armv7 /usr/bin/hostrecord
hostrecord -version
```

Then install the service files from the [feed repository](https://github.com/kixorz/openwrt-feed/tree/main/net/hostrecord/files): `hostrecord.config` as `/etc/config/hostrecord` (`chmod 600`, it will contain the secret) and `hostrecord.init` as `/etc/init.d/hostrecord` (`chmod +x`).

**From the package feed.** The OpenWrt package (binary, UCI config and init script, depends on `ca-bundle`) is built and published by [kixorz/openwrt-feed](https://github.com/kixorz/openwrt-feed). Add the feed and run `apk add hostrecord`, see its README.

### 3. Configure and start

The service reads `/etc/config/hostrecord` (UCI):

| Option | Default | Environment variable | Description |
|--------|---------|----------------------|-------------|
| `if` | required | `HOSTRECORD_IF` | Public interface, for example `eth2` on a Turris Omnia |
| `stack` | `0` | `HOSTRECORD_STACK` | 0 dual stack, 1 IPv4 (A), 2 IPv6 (AAAA) |
| `dns_zone` | required | `HOSTRECORD_DNS_ZONE` | Route 53 hosted zone ID |
| `dns_name` | required | `HOSTRECORD_DNS_NAME` | Record name. If your zone is `example.com`, use `home.example.com` |
| `dns_ttl` | `60` | `HOSTRECORD_DNS_TTL` | TTL in seconds |
| `ipv6_temporary` | `0` | `HOSTRECORD_IPV6_TEMPORARY` | `1` also publishes IPv6 temporary (privacy) addresses, see below |
| `aws_key` | | `HOSTRECORD_AWS_KEY` | Access key ID of the IAM user |
| `aws_secret` | | `HOSTRECORD_AWS_SECRET` | Secret access key of the IAM user |
| `network` | | | Optional. Logical netifd interface (`wan`) whose ifup/ifdown reloads the service |

```sh
uci set hostrecord.default.if='eth2'
uci set hostrecord.default.stack='0'
uci set hostrecord.default.dns_zone='Z000ABCDEFABCD'
uci set hostrecord.default.dns_name='home.example.com'
uci set hostrecord.default.dns_ttl='60'
uci set hostrecord.default.aws_key='AKIAABCDEF012345678'
uci set hostrecord.default.aws_secret='3vzAPs4863oYqg9KgQ+tXDl414359XcO-01'
uci commit hostrecord
/etc/init.d/hostrecord enable
/etc/init.d/hostrecord start
```

The same can be done in LuCI. Changing the file restarts the service.

The init script does not start the daemon when a required option is missing or invalid, it logs which one instead.

## How it behaves

- At startup all current addresses of the interface are published.
- **All addresses of a family are published together.** If the interface has two global IPv6 addresses, the `AAAA` record set contains both. When one is removed, the record set is updated; when the last address of a family is removed, that record set is deleted.
- Addresses are published as they are: private IPv4 addresses and IPv6 unique local addresses too. Point `if` at the interface that carries your public addresses.
- **IPv6 temporary (privacy, RFC 4941) addresses are skipped by default.** The kernel creates them for outgoing connections and replaces them every few hours or days, so the `AAAA` record would keep changing and point at an address that disappears. Set `ipv6_temporary` to `1` to publish them as well. Stable SLAAC addresses, DHCPv6 addresses, and IPv4 secondary addresses are never affected. Tentative addresses (duplicate address detection still running) are published once they become usable.
- If the interface does not hold an address of a family at startup, an existing record of that family in Route 53 is left alone until an address of that family appears or disappears.
- A short-lived outage of Route 53 or the network only delays the update: the latest state is retried until it succeeds, and a newer address change replaces a pending older one.
- The interface is matched by name, so interfaces that are removed and recreated (ppp, wan) and interfaces that appear late work. If the interface is missing at startup the daemon waits for it.
- A netlink buffer overflow or a lost subscription does not end the daemon: it re-reads the interface, publishes what is there and removes what is gone.
- Deleting a record works even if its TTL or values differ from what hostrecord would write: the live record set is read first.
- SIGTERM (sent by procd) and SIGINT shut the daemon down cleanly.

## Troubleshooting

Messages go to the system log:

```sh
logread -e hostrecord          # daemon and init script
logread -f -e hostrecord       # follow
/etc/init.d/hostrecord status
```

| Symptom | Likely cause |
|---------|--------------|
| `hostrecord.default.<option> is not set, not starting` | A required UCI option is empty. Set it and `uci commit hostrecord` |
| `waiting for it` / interface not found | The name in `if` is wrong (check `ip addr`), or the interface (pppoe) is not up yet. It starts publishing when the interface appears |
| `AccessDenied`, `InvalidClientTokenId`, `SignatureDoesNotMatch` | Wrong key or secret, or the zone ID does not match the stack parameter |
| `RequestExpired`, `signature expired`, or nothing for a while after boot | **The router clock is wrong.** AWS rejects requests signed more than a few minutes off. Routers without a battery clock start with an old date until NTP syncs. Hostrecord retries with growing delays (up to 5 minutes) and publishes once the clock is right, check `date` and that `sysntpd` has servers |
| `x509: certificate signed by unknown authority` | `ca-bundle` is not installed, or the clock is wrong (certificates look not yet valid) |
| Record never appears | Check the name is inside the hosted zone, and `stack` matches the address families of the interface |

## License

Hostrecord is released under the MIT License, see [LICENSE.md](LICENSE.md).
