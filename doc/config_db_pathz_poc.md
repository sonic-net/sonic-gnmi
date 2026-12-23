# Lab playbook: CONFIG_DB gNMI path authorization

This prototype adds path checks to Get, Set, and Subscribe. It uses the exact
Common Name (CN) of a verified TLS client certificate. It does not enable gRPC
method authorization and is not for deployment. A hermetic test proves the
behavior (next section). The physical lab steps below were never run; their
outcomes are expected results, not lab evidence.

## What the hermetic test proves

Anyone can repeat it, with no device and no lab. It starts the real server on
a loopback port with a real mutual-TLS handshake against a private Redis:

```bash
bazel test //gnmi_server:gnmi_server_test \
  --test_filter='TestConfigPathzMTLS|TestConfigPathzReload' \
  --test_output=errors
```

- Test certificates for the allowed, denied and bystander CNs come from one
  generated CA. The server requires and verifies the client certificate. A
  client with a certificate from another CA, or none, fails the handshake.
- Get, Set and Subscribe are permitted for the allowed CN and return
  `PermissionDenied` for the denied CN, both on one live server.
- An empty `GNMI_PATHZ_RULE` table leaves all clients unchanged. A CN with no
  rules (the bystander) keeps its existing access.
- Changing `action` in `CONFIG_DB` takes effect on the next call without a
  restart or reconnect: a denied read becomes permitted, a permitted client
  is revoked on its open connection, and deleting the rules restores the
  baseline.
- An established Subscribe stream is ended with `PermissionDenied` after
  revocation, by the check before each send and, for an idle stream, by the
  periodic recheck (shortened in the test).
- `union_replace` returns `Unimplemented` under an active policy.
- The rows of the design's `GNMI_PATHZ_RULE` example compile with the server.

Permitted requests are asserted to pass the path policy, not to succeed: the
test interface does not exist, so downstream results are not checked.

## What still needs the physical lab

The test does not cover, and only a lab run can show:

- The Bazel-built `telemetry` binary on the DUT image: architecture, runtime
  libraries, systemd or container launch, and the `-config_db_pathz` flag set.
- Real `gnmic` clients, real certificates from the lab CA, and the existing
  `GNMI_CLIENT_CERT` role check on the DUT.
- Real interface data: a successful Get, Set and Subscribe sample for the
  permitted client, and restoring the port description.
- Rollback to the original executable and configuration.
- Latency and load. Every check scans Redis with `KEYS`, so this is
  not qualified.
- Multi-ASIC: only the default namespace is read.

## Set up the lab

1. Reserve a dedicated physical lab device, not a production device. Confirm
   the original telemetry service is healthy. Record its executable path,
   SHA-256, owner, mode, launch configuration, TLS settings, and service
   supervisor. Back up the executable and launch configuration. Use the
   platform's normal stop and start procedure; do not overwrite a running
   executable. Keep an independent console for rollback.
2. From this checkout run `bazel build //cmd/telemetry:telemetry`. Obtain the
   executable path with `bazel cquery --output=files //cmd/telemetry:telemetry`.
   Check its architecture and runtime library dependencies against the lab
   image before staging the candidate.
3. Generate the certificates below on the lab workstation. Keep the test CA
   key and client keys there, outside Git. Transfer only the test CA
   certificate, server certificate, and test server key to the service's
   lab-only TLS directory. Do not copy any existing credentials.
4. Configure telemetry with `-config_db_pathz -client_auth=cert
   -config_table_name=GNMI_CLIENT_CERT -gnmi_translib_write=true
   -unix_socket=`, the lab bind address and port, and explicit `-ca_crt`,
   `-server_crt`, `-server_key`, `-ca_cert_lnk`, `-server_cert_lnk`,
   `-server_key_lnk` and `-grpc_meta` paths for the test certificates and
   metadata. Keep TLS certificate verification enabled. The existing
   certificate role check still runs. Verify neither key exists, then set the
   same temporary baseline role for both CNs:

   ```bash
   sonic-db-cli CONFIG_DB HSET 'GNMI_CLIENT_CERT|pathz-writer' 'role@' gnmi_readwrite
   sonic-db-cli CONFIG_DB HSET 'GNMI_CLIENT_CERT|pathz-reader' 'role@' gnmi_readwrite
   ```

   This gives both clients the same baseline access so the demo isolates the
   new path check.
5. Confirm `sonic-db-cli CONFIG_DB KEYS 'GNMI_PATHZ_RULE|*'` returns no keys.
   Stop telemetry,
   install the candidate at the recorded path with the original owner and
   mode, and start it with the lab flags. Restore the original immediately
   if it does not start. Pick one lab port not carrying traffic. Confirm both
   clients can Get, Set, and Subscribe to its OpenConfig `description` with no path rules.
   Record the description including whether it is absent. Adapt the
   `Ethernet0` and path spelling below to the selected port and model.

In an empty, owner-only directory outside the checkout, set `lab_dns` to
the reserved device's certificate DNS name, then run:

```bash
umask 077
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Pathz Lab CA' \
  -addext 'basicConstraints=critical,CA:TRUE' -keyout ca.key -out ca.crt
openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$lab_dns" \
  -keyout server.key -out server.csr
printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$lab_dns" > server.ext
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -days 1 -extfile server.ext -out server.crt
printf 'extendedKeyUsage=clientAuth\n' > client.ext
for cn in pathz-writer pathz-reader; do
  openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$cn" -keyout "$cn.key" -out "$cn.csr"
  openssl x509 -req -in "$cn.csr" -CA ca.crt -CAkey ca.key -CAserial ca.srl \
    -days 1 -extfile client.ext -out "$cn.crt"
done
```

## Install a policy and run the demo

From the DUT console use `sonic-db-cli CONFIG_DB`; first confirm the six
`pathz-` keys in the commands do not already exist. The table schema is in
[sonic-buildimage #29087](https://github.com/sonic-net/sonic-buildimage/pull/29087).
These temporary commands do not save configuration to disk. They write the
rows one by one, so a client can briefly see a partial policy; the hermetic
test writes them in one transaction.

```bash
p='/openconfig-interfaces:interfaces/interface[name=Ethernet0]/config/description'
sonic-db-cli CONFIG_DB HSET 'GRPC_AUTHZ_PRINCIPAL|pathz-writer' 'roles@' pathz-demo
sonic-db-cli CONFIG_DB HSET 'GRPC_AUTHZ_PRINCIPAL|pathz-reader' 'roles@' pathz-demo
sonic-db-cli CONFIG_DB HSET 'GNMI_PATHZ_RULE|pathz-writer-read' principal pathz-writer path "$p" mode READ action PERMIT
sonic-db-cli CONFIG_DB HSET 'GNMI_PATHZ_RULE|pathz-writer-write' principal pathz-writer path "$p" mode WRITE action PERMIT
sonic-db-cli CONFIG_DB HSET 'GNMI_PATHZ_RULE|pathz-reader-read' principal pathz-reader path "$p" mode READ action DENY
sonic-db-cli CONFIG_DB HSET 'GNMI_PATHZ_RULE|pathz-reader-write' principal pathz-reader path "$p" mode WRITE action DENY
```

On the workstation, set `endpoint` to the lab DNS name and port. Use `gnmic`
with the test CA and the matching client certificate and key. Set `p` to the
same path as on the DUT.

```bash
run() {
  local cn=$1
  shift
  gnmic --address "$endpoint" --tls-ca ca.crt \
    --tls-cert "$cn.crt" --tls-key "$cn.key" "$@"
}
for cn in pathz-writer pathz-reader; do
  run "$cn" get --path "$p"
  run "$cn" set --encoding json_ietf --update-path "$p" \
    --update-value '{"description":"pathz-poc"}'
  run "$cn" subscribe --mode once --path "$p"
done
```

The writer should succeed on all three RPCs. The reader should receive
`PermissionDenied` on all three. Check the original description before
repeating the Set, and do not leave the lab description modified.

Without restarting telemetry, change `pathz-reader-read` to `PERMIT`:

```bash
sonic-db-cli CONFIG_DB HSET 'GNMI_PATHZ_RULE|pathz-reader-read' action PERMIT
```

Repeat Get, Set, and Subscribe with the reader certificate. Get and
Subscribe should succeed; Set should still be denied. Delete just the four
temporary rules. Verify the table is empty; both clients should see the baseline
behavior again. Confirm the service did not restart while changing policy.

## Restore and release

Restore the port description, remove only the temporary rule, principal, and
certificate-role entries, and verify those exact keys are absent. Stop the
candidate; restore the original executable, service configuration and TLS
settings. Verify the original checksum, owner and mode, restart normally, and
check health with the lab's baseline procedure. Remove the staged candidate,
temporary TLS files and throwaway keys. Record sanitized RPC results and the
rollback checks, then release the reservation and verify the lab is unlocked.
If rollback cannot be verified, keep the reservation for recovery.

The candidate reads a bounded policy from the local database on each check.
It rechecks subscription authorization before sending and periodically while
idle. An invalid or unreadable policy fails closed. This prototype does not
qualify performance, distributed path routing, image upgrades, or production
policy management. For enrolled clients, it permits only OpenConfig paths
without a target: a rule with a `target` makes the policy invalid, and an
invalid policy returns `Unavailable` to every client until it is fixed. Other
backends cannot share the same path normalization contract yet. The design
doc lists every deviation from the design. `union_replace` is unsupported
while the policy is active. Without `-config_db_pathz`, the file-based
`-pathz_policy` behavior is the same as on master.
