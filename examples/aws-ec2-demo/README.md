# AWS EC2 demo

A step up from `random-demo`: a real EC2 web server in its own VPC, with state, locking and secrets
handled by the self-hosted backend. It's still a Pulumi YAML program, so the CLI is all you need.

```
awsProvider (pulumi:providers:aws, region + default tags)
vpc 10.42.0.0/16
├── gateway                   internet gateway
├── subnet 10.42.1.0/24       public, first AZ
│   └── webServer             t3.micro, Amazon Linux 2023, IMDSv2, encrypted gp3 root disk,
│                             python http.server on :80 via systemd
├── routeTable
│   ├── defaultRoute          0.0.0.0/0 -> gateway
│   └── routeTableAssociation
└── webSecurityGroup
    ├── allowHttpIn           tcp/80 from `allowedCidr`
    └── allowAllOut
dbPasswordParam               SSM SecureString, value from a Pulumi secret
```

There's no SSH and no key pair. The only way in is port 80.

**Cost:** a t3.micro plus its public IPv4 address cost roughly $0.015/hour, or about $0.35 a day,
in eu-north-1. A t3.micro may be covered by the AWS free tier. The VPC, subnet, route table,
security group and standard SSM parameter are free. **Run `pulumi destroy` when you're done.**

## Prerequisites

- The self-hosted server running, and your shell logged in to it. Do steps 1 and 2 of
  [docs/local-testing.md](../../docs/local-testing.md).
- AWS credentials allowed to manage EC2/VPC resources and SSM parameters, e.g.
  `export AWS_PROFILE=my-sandbox`. The credentials stay on your machine: the CLI and the AWS
  provider use them directly, and they never go to the backend or into state.

## Walkthrough

```sh
cp -r examples/aws-ec2-demo /tmp/aws-ec2-demo && cd /tmp/aws-ec2-demo
export AWS_PROFILE=<your profile>
aws sts get-caller-identity          # sanity check: the account you expect?

pulumi stack init demo-org/aws-ec2-demo/dev
pulumi config set region eu-north-1                       # or any region you like
pulumi config set allowedCidr "$(curl -s https://checkip.amazonaws.com)/32"   # only you can reach it
pulumi config set --secret dbPassword 'S3cure-demo-passw0rd'

pulumi preview          # about a dozen resources to create; the "View Live" link opens the preview in the console
pulumi up --yes         # about 1–2 minutes
```

The web server needs another 30–60 seconds after `up` to boot. Then:

```sh
curl "$(pulumi stack output url)"
open "$(pulumi stack output url)"                   # macOS
pulumi stack output dbPassword --show-secrets       # decrypted by the backend
aws ssm get-parameter --name "$(pulumi stack output ssmParameter)" --with-decryption \
  --query Parameter.Value --output text             # the same value, decrypted by AWS KMS
```

Open the console (<http://127.0.0.1:8080>) to look at the stack:

- **Resources** shows the tree above. Click `webServer` to see its instance ID, public IP and
  AMI. `userData`, `dbPassword` and other secret values show as `[secret]`.
- **Updates → #1** shows the timeline of every create, in the order AWS finished them.

## Things to try

**Update in place.** Change a tag or the instance type. Pulumi stops and starts the instance, and
the IP changes.

```sh
pulumi config set instanceType t3.small
pulumi up --yes
```

**Replace.** The user data is set to replace the instance when it changes. Watch the
create-before-delete order in the console's update timeline.

```sh
pulumi config set greeting "Replaced at $(date +%H:%M)"
pulumi up --yes
```

**Drift and refresh.** Change something outside Pulumi, then let refresh find it.

```sh
aws ec2 create-tags --resources "$(pulumi stack output instanceId)" --tags Key=Owner,Value=someone-else
pulumi refresh --yes        # picks up the new tag; the console shows the change on webServer
pulumi up --yes             # puts it back the way the program says
```

**Locking.** Start `pulumi up` in two terminals at once. The second fails with
`Another update is currently in progress`. Kill a running `up` with Ctrl-C twice, then run
`pulumi cancel` to release the lock. Otherwise the lease expires on its own after about 5 minutes.

**State history.** `pulumi stack history`, `pulumi stack export --version 1`, and the
**Updates** tab all read from the backend's stored versions.

## Clean up

```sh
pulumi destroy --yes        # about 1–2 minutes; deletes everything above
pulumi stack rm --yes
```

Check the EC2 console, or run
`aws ec2 describe-instances --filters Name=tag:Project,Values=aws-ec2-demo --query 'Reservations[].Instances[].State.Name'`.
It should report nothing, or `terminated`.

## Notes

- AMI lookup: `aws:ec2:getAmi` picks the newest Amazon Linux 2023 x86_64 image each run. When
  Amazon publishes a new AMI, `pulumi up` would replace the instance. To avoid that, pin `ami` to
  a fixed ID from `pulumi stack output amiId`.
- The greeting goes into a shell heredoc. Avoid `$` and backticks in it.
- Every AWS resource gets the tags `Project=aws-ec2-demo`, `Stack=<stack>` and
  `ManagedBy=stewrd`, through the provider's `defaultTags`.
- This was checked against AWS provider v7.55 with `pulumi preview`. It passed the type check and
  failed only because the test used dummy credentials. It has not been deployed by the author.
  If something fails on a real account, check the error in the console's update timeline.
