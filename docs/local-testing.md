# Trying it out locally

This walks you through starting the server, pointing the `pulumi` CLI at it, deploying a throwaway
stack, and viewing that stack in the web console. The example stack only uses the `random` provider
(random names and passwords), so **nothing real is created and you need no cloud credentials**.

You need `go`, Docker and the `pulumi` CLI. The example is a Pulumi YAML program, so you don't need
Node, Python or anything else.

## 1. Start the server

In terminal 1, from the repo root:

```sh
make run
```

This starts Postgres and a stand-in for Google Cloud Storage with Docker Compose (`make dev`),
builds stewrd, and runs it on `127.0.0.1:8080` with these settings:

- `STEWRD_USER` is your login, and you're the first org admin.
- `STEWRD_ORG` is the installation's one org, `demo-org`. Every stack name starts with it.
- `STEWRD_BOOTSTRAP_TOKEN` sets a known access token. If you leave it out, the server makes a random
  token on first start and prints it once in its log.
- State lives in the compose Postgres and GCS stand-in, and the generated `master.key` in `./data`. To start
  over, stop the server, run `docker compose down -v` (this deletes the database) and delete
  `./data`.
- Port 8080, 55432 or 54443 taken? Use e.g. `make run PORT=8090 STEWRD_PG_PORT=5544
  STEWRD_GCS_PORT=4443`, and change the URLs below to match.

Leave it running. Every request the CLI makes shows up in this terminal's log.

## 2. Point the CLI at it (without touching your normal login)

In terminal 2. `PULUMI_HOME` gives this shell its own credentials and plugin cache, so your usual
`pulumi login` (for example an S3 backend) stays exactly as it is:

```sh
export PULUMI_HOME=/tmp/stewrd-home   # separate from ~/.pulumi
export PULUMI_ACCESS_TOKEN=local-test-token
export PULUMI_SKIP_UPDATE_CHECK=true
export PULUMI_CONSOLE_DOMAIN=127.0.0.1:8080       # optional: makes the CLI's "View Live" links work

pulumi login http://127.0.0.1:8080
pulumi whoami -v
```

`whoami -v` should print `User: me` and `Organizations: demo-org`.

> To go back to your normal setup, open a new shell, or run
> `unset PULUMI_HOME PULUMI_ACCESS_TOKEN PULUMI_CONSOLE_DOMAIN`.

## 3. Create the stack

Copy the example program somewhere outside the repo and create a stack. Stack names are
`<org>/<project>/<stack>`:

```sh
cp -r examples/random-demo /tmp/random-demo
cd /tmp/random-demo

pulumi stack init demo-org/random-demo/dev
pulumi config set --secret dbPassword 'correct-horse-battery-staple'
cat Pulumi.dev.yaml     # the value is stored as "secure: ..." ciphertext produced by the server
```

The CLI prints the stack as `demo-org/dev`. It drops the project name when it matches the
current directory's project. You don't need a passphrase or KMS key. The server encrypts the secret with its own per-stack key.

## 4. Deploy

```sh
pulumi up --yes
```

The first run downloads the `random` provider plugin into `PULUMI_HOME`, which takes a few
seconds. Then:

```sh
pulumi stack output                    # passwords show as [secret]
pulumi stack output --show-secrets     # decrypted by the server
pulumi stack ls                        # the URL column links to the console
```

## 5. Look at it in the web console

Open <http://127.0.0.1:8080> and sign in with the token `local-test-token`.

- **Stacks** lists `demo-org / random-demo / dev`.
- **Overview** shows outputs (secrets stay masked), tags and recent updates.
- **Resources** shows the resource tree. `suffix` is a child of `serverName`. Click a resource to
  see its inputs and outputs.
- **Updates**: click an update to see its timeline.

## 6. Try a few more things

```sh
# Change something and deploy again. Only the suffix gets replaced.
sed -i.bak 's/length: 6/length: 8/' Pulumi.yaml
pulumi preview                     # the "View Live" link opens the preview in the console
pulumi up --yes -m "Longer suffix"

pulumi refresh --yes
pulumi stack history
pulumi stack tag set owner me
pulumi stack export > state.json   # full state, with secrets still encrypted

# A second stack in the same project.
pulumi stack init demo-org/random-demo/prod
pulumi config set --secret dbPassword 'another-one'
pulumi up --yes
pulumi stack select demo-org/random-demo/dev
```

Locking: run `pulumi up` in two shells at the same time and the second one fails with
`Another update is currently in progress`. If a CLI is killed mid-update, `pulumi cancel` frees the
lock. Otherwise the lock expires on its own after about 5 minutes.

## 7. Clean up

```sh
pulumi destroy --yes
pulumi stack rm --yes                       # removes demo-org/random-demo/dev

# If you created prod as well:
pulumi stack select demo-org/random-demo/prod
pulumi destroy --yes && pulumi stack rm --yes

pulumi logout
rm -rf /tmp/random-demo /tmp/stewrd-home
```

Then stop the server (Ctrl-C). For a clean slate, run `docker compose down -v` (deletes the database) and delete `./data`.

## Watch an update live

[examples/slow-demo](../examples/slow-demo/Pulumi.yaml) is a local-only stack whose resources each
sleep a few seconds (using Pulumi's `command` provider), so you can watch the console's live view:

```sh
cp -r examples/slow-demo /tmp/slow-demo && cd /tmp/slow-demo
pulumi stack init demo-org/slow-demo/dev
pulumi up --yes           # open the "View Live" link, or the "watch live" badge on the stack page
pulumi config set stepSeconds 6 && pulumi up --yes   # updates and a replacement, more slowly
pulumi destroy --yes && pulumi stack rm --yes
```

## Next: a real cloud stack

[examples/aws-ec2-demo](../examples/aws-ec2-demo/README.md) deploys an EC2 web server in its own
VPC, using your own AWS credentials, against this same backend. It costs a few cents an hour while
running, so remember to destroy it afterwards.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `[401] Unauthorized` | `PULUMI_ACCESS_TOKEN` doesn't match a server token. Check the bootstrap token, or create one with `STEWRD_DATABASE_URL=postgres://stewrd:stewrd@127.0.0.1:55432/stewrd?sslmode=disable ./bin/stewrd token create -user me`. |
| `Organization 'x' not found` | The org in the stack name isn't the installation's org (`STEWRD_ORG`, `demo-org` here). |
| `[403] Forbidden: you need write access…` | Your access level on that stack is too low. An org admin can change it on the stack's **Access** tab in the console. |
| `address already in use` | Something else is on port 8080. Use `-addr 127.0.0.1:<other port>` and change the URLs above to match. |
| No console links in CLI output | Set `PULUMI_CONSOLE_DOMAIN=127.0.0.1:8080` (host:port, no scheme). |
| CLI still talks to your old backend | `PULUMI_HOME` isn't exported in this shell. Check with `pulumi whoami -v`. |
