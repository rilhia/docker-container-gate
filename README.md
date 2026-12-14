<div align="center">
  <img src="docs/images/header.png" alt="docker-container-gate" width="100%">
</div>

<div align="center">

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8.svg)](https://go.dev/)
[![Docker Compose](https://img.shields.io/badge/docker-compose-2496ED.svg)](#installing-and-running)
[![Tailscale](https://img.shields.io/badge/built%20with-tsnet-black.svg)](https://tailscale.com/kb/1244/tsnet)

</div>

# docker-container-gate: Identity-Aware Access to Your Docker Containers
**Put Tailscale identity in front of your Docker containers, and choose who can open each one from a simple page.**

> [!IMPORTANT]
> **You need a Tailscale account.** It sounds obvious, but it has to be said. The gateway has no logins of its own. It relies on Tailscale to say who everyone is, so without an account on a Tailscale network there is nothing for it to join. If you don't have one yet, sign up at [tailscale.com](https://tailscale.com/).

> [!NOTE]
> This is a small, basic example built to show identity aware networking with `tsnet`. It does what it says on the tin, but it is not production ready. 

> [!TIP]
> **Allergic to instructions? Let an LLM do the talking.** 🤖
> Paste [this conversational setup prompt](SETUP_WITH_AN_LLM.md) into any AI assistant and it will walk you through installing the gateway and setting it up in Tailscale, one step at a time.

---

## 📖 Table of Contents
* [Prefer a Conversation?](#prefer-a-conversation)
* [What is docker-container-gate?](#what-is-docker-container-gate)
  * [What does it actually do?](#what-does-it-actually-do)
  * [Why I Built This](#why-i-built-this)
  * [Why Not Just Ask an Admin?](#why-not-just-ask-an-admin)
* [Who This Is For](#who-this-is-for)
* [Privacy & Security](#privacy--security)
* [Installing and Running](#installing-and-running)
* [Setting It Up in Tailscale](#setting-it-up-in-tailscale)
* [Configuring Your Settings](#configuring-your-settings)
* [Using It](#using-it)
* [How It Works](#how-it-works)
* [Troubleshooting](#troubleshooting)
* [Known Limits](#known-limits)
* [Get in Touch](#get-in-touch)
* [How the Code is Organised](#how-the-code-is-organised)
* [Development](#development)
* [License](#license)
* [Disclaimer](#disclaimer)

---

<a id="prefer-a-conversation"></a>
## 💬 Prefer a Conversation?
Let's be honest, most of us would rather ask a question than dig through a wall of text to find the one line that matters. So I put together this LLM prompt for that.

[**SETUP_WITH_AN_LLM.md**](SETUP_WITH_AN_LLM.md) is a prompt. Copy it, paste it into any AI chat, and it talks you through the install and the Tailscale setup one step at a time. You tell it what you are running and whether you are a Tailscale admin, and it works from there. If something goes wrong, paste the error and it helps you fix it.

The full details are all below if you would rather read.

---

<a id="what-is-docker-container-gate"></a>
## 🌟 What is docker-container-gate?
**docker-container-gate** is one small container that sits in front of your other Docker containers. It joins your Tailscale network, finds your containers through the Docker socket, and lets you choose who can open each one. There are no passwords and no user database. Tailscale tells the gateway who is calling, using `tsnet` and WhoIs.

<a id="what-does-it-actually-do"></a>
### 🚀 What does it actually do?
For each container you choose one of four options:

| Option | Who gets in |
|---|---|
| **Only me** | The node owner. This is the default for every container. |
| **Specific people** | Tailscale logins signed into your tailnet that you type in, such as `alice@example.com`, or a whole domain such as `*@example.com`. |
| **All Tailscale users** | Anyone signed in to your tailnet. |
| **Everyone** | Anyone on the internet, through Tailscale Funnel. They are anonymous guests. |

* **Private by default.** A new container is visible to the node owner only, and nothing is exposed until you open it up to other users.
* **Apps run unchanged.** Each app is served at the root of its own gateway port, so apps that link to `/static/app.js` and similar paths just work.

<a id="why-i-built-this"></a>
### Why I Built This
Developer advocates are always knocking something up that would be really useful to someone with a particular use case in mind. The hard part is showing it off. We all know we need to be super careful with access points into our networks, so getting someone outside to see your code usually means a long conversation with a network admin. This was built to make that conversation a lot shorter for people using Tailscale.

Imagine a developer advocate running demos on their own machine in Docker. They want a colleague to see one container, a customer to see another and a conference audience to see a third. They often have no access to the Tailscale admin console.

Tailscale can already do all of this, but it takes an admin. Sharing a service with specific people means writing access rules in the tailnet policy file, and putting a service behind identity means setting up a sidecar per container. Waiting for that is the slow part. So I built something you start yourself:

1. **Be independent:** you decide who sees your own demos, without waiting for an admin each time.
2. **Be identity aware:** the gateway never stores who people are. It asks Tailscale every time.
3. **Be small:** four options and no more, so it is easy to understand and explain.

<a id="why-not-just-ask-an-admin"></a>
### Why Not Just Ask an Admin?
I know an admin could set this up for each person who asks. Here is why I do not think that scales for demos.

* **The documented way to give a container its own identity is a sidecar.** That is a Tailscale container running next to the app, with the app's `network_mode` pointed at it, plus a serve config that names the port to proxy. Each sidecar joins the tailnet as its own node, so every container you want to demo means a new node to set up, and its access rules to write in the policy file.
* **Demo containers come and go quickly.** Developer advocates build and rebuild them all the time. Asking an admin to repeat that setup for each one is not going to go down well.
* **There is a lighter option, but it works per device.** Tailscale also documents running Tailscale Serve on one machine and sharing several containers from it. That avoids a sidecar for each container, but the access grant in that example is for the device, not for each container. So it does not let you give different people different containers.

This gateway is one node that an admin only has to allow once. After that, the developer advocate decides who sees each container, in a few minutes, from the owner page. The few settings an admin does need to allow are listed in [Setting It Up in Tailscale](#setting-it-up-in-tailscale). The main one is Funnel, for the people or devices that need it.

---

<a id="who-this-is-for"></a>
## 👤 Who This Is For

Anyone who runs containers on their own machine and wants to share them with named people on a Tailscale network OR the outside world, without being a Tailscale admin.

### Prerequisites

* **Docker with Compose**, running on a machine you control.
* **A Tailscale account.** This is required. You sign the gateway in with it the first time it starts, and it has to be a member of the tailnet (the Tailscale network) you want to use. The people you share with need a Tailscale account too, unless an app is set to **Everyone**.
* **An admin's agreement** for a few settings, if you are not the admin yourself. See [Setting It Up in Tailscale](#setting-it-up-in-tailscale).

Nothing else. No auth key and no `.env` file.

---

<a id="privacy--security"></a>
## 🔒 Privacy & Security

* **No password store.** Identity comes from Tailscale, so there is nothing to sign up for and nothing to leak.
* **Public visitors are always guests.** Funnel connections are detected from the connection itself, not from anything the visitor sends. A guest never has a login, so they can never match a person rule or the owner check.
* **The owner page resists other websites.** It checks the Host header, requires a custom header and a JSON body, and refuses cross site requests.
* **Rules are checked on every request**, including websockets.

> [!WARNING]
> * A node added under your own login has **your** network access. If it were compromised, so could be anything you can reach.
> * Setting an app to **Everyone** puts it on the public internet.


---

<a id="installing-and-running"></a>
## 🛠️ Installing and Running

```bash
git clone https://github.com/rilhia/docker-container-gate.git
cd docker-container-gate
docker compose up -d --build
docker compose logs -f docker-container-gate
```

1. On first start the logs print a Tailscale **sign in URL**. Open it in a browser and sign in.
2. Wait for the `ready:` line. It shows the gateway address and the node owner, which should be your own login.
3. Open `https://docker-container-gate.<your-tailnet>.ts.net`.

The login is saved in a Docker volume called `gate-state`, so restarts need no sign in.

To let the gateway reach another container, put that container on the `gate-net` network. In its compose file:

```yaml
services:
  myapp:
    networks: [gate-net]
networks:
  gate-net:
    external: true
```

Or for a running container: `docker network connect gate-net myapp`. The owner page shows this command for any container that is not attached yet.

---

<a id="setting-it-up-in-tailscale"></a>
## 🧩 Setting It Up in Tailscale

Very little, and no auth key. If you are not an admin, these are the things to ask for:

1. **MagicDNS** and **HTTPS certificates** turned on once (DNS page of the admin console). MagicDNS has to be on, or the gateway will treat everyone as a guest, you included.
2. **Funnel** allowed for the person who runs the gateway. Funnel is off by default. It works once the policy file has a funnel node attribute, which Tailscale adds for every member when someone first turns Funnel on. Check yours has one, and if you would rather limit it to one person, see below. The gateway always uses Funnel and will not start without it.
3. Your colleagues must be able to **reach your device** under the tailnet policy. The gateway can only narrow who gets in. It can never widen it.


### What an Admin Needs to Do
There are two jobs, both done in the Tailscale admin console. Only an admin can change these settings, so if that isn't you, send this section to your admin.

#### 1. Turn on MagicDNS and HTTPS certificates
The gateway needs both. Without MagicDNS, devices reach it through Funnel instead of directly over the tailnet, and everyone is treated as a guest, the owner included.

1. Open the **DNS** page.
2. Turn on **MagicDNS**.
3. Turn on **HTTPS Certificates**. Tailscale asks you to accept that your machine names and tailnet DNS name are published on a public ledger.

#### 2. Allow Funnel
Funnel is controlled by the `funnel` node attribute in the policy file. The policy below targets every member of the tailnet:

```json
"nodeAttrs": [
  {
    "target": ["autogroup:member"],
    "attr":   ["funnel"]
  }
]
```

If you would rather limit it to one person, change the target to their login. Use exactly the login they sign in to Tailscale with:

```json
"nodeAttrs": [
  {
    "target": ["alice@example.com"],
    "attr":   ["funnel"]
  }
]
```

1. Open the **Access controls** page. That is the policy file editor.
2. Find the `nodeAttrs` block and change the `target`. Leave everything else alone.
3. Save. The editor checks the file as you save it.


### Who is the node owner?
The Tailscale user who owns the gateway's node, on any of their devices. If you sign in with your own account, that is you. Nobody else can be an owner. The startup log prints the node owner so you can check.

---

<a id="configuring-your-settings"></a>
## ⚙️ Configuring Your Settings
Settings are environment variables. The defaults work and don't need changing for this version. However, they can be changed inside the `docker-compose.yml`.

| Setting | What it does |
|---|---|
| **`TS_HOSTNAME`** | The node name on your tailnet. Defaults to `docker-container-gate`. |
| **`GATE_NETWORK`** | The Docker network the gateway watches. Defaults to `gate-net`. |
| **`TS_STATE_DIR`** | Where the Tailscale login is kept. Defaults to `/var/lib/tsnet`, which is the `gate-state` volume. |
| **`DOCKER_SOCKET`** | Where the Docker socket is inside the container. Defaults to `/var/run/docker.sock`. |
| **`GATE_STORE`** | Where your saved choices are kept. Defaults to a file in the state folder. |

---

<a id="using-it"></a>
## 💬 Using It

1. Open the gateway as the node owner. You see an **Owner page** link.
2. Pick an option for a container and press **Save**. If the app has more than one port, enter the one it listens on inside the container. Saving exposes it.
3. Send people the link shown on the card. Anyone who is not allowed gets a plain 403 that says why.

Containers that expose no ports are not listed, because there is nothing to proxy to. Changes apply at once.

---

<a id="how-it-works"></a>
## 🧠 How It Works

Each app is served at the root of its own gateway port, for example `https://<gateway>:9001/`. When you set a container up on the owner page, you can choose the gateway port yourself, between 1024 and 65535, or leave it at 0 and let the gateway pick one when you click `Save`. An app that is open to everyone can only use 8443 or 10000, because those are the only funnel ports besides 443, which the portal uses. So at most two apps can be open to everyone at once.

My first version of this started out serving each app under a path like `/apps/<name>/`, and it didn't take long to hit problems. A few of my apps were using root relative paths which led to issues when they ran. As a quick fix I switched to a different port for each app instead. It isn't the prettiest solution, but it works with apps as they are, with nothing to change in them.

When someone opens an app, the gateway asks Tailscale who they are, checks the rule you saved, and only then passes the request on. The app also receives the caller's identity in `X-Tailscale-User` headers, so an app can use it if it wants to.

---

<a id="troubleshooting"></a>
## 🛠️ Troubleshooting
> [!NOTE]
> If you hit something not covered here, please open an issue and I will help.

**The log says `Funnel is not available`.**
HTTPS certificates or Funnel are not enabled for this node. Ask your admin, then run `docker compose restart`.

**The Owner cannot see the Owner's screen.**
MagicDNS is not enabled.

**I cannot see a sign in link in the logs.**
The state volume may already hold a login. Look for the `ready:` line instead.

**The log says `cannot listen on gateway port`.**
Something else is using that port. Choose another on the owner page.

**A container is missing from the owner page.**
It exposes no port, or it is not running. Check with `docker ps`.

**The gateway cannot reach a container.**
It is not on `gate-net`. Use the `docker network connect` command shown on the owner page.

**Someone gets a 403.**
They are not allowed under the option you chose, or the tailnet policy does not let them reach the device.

---

<a id="known-limits"></a>
## ⚠️ Known Limits

* Only two apps can be open to everyone at once (ports 8443 and 10000).
* The gateway does not manage Tailscale itself and does not remove anyone from a tailnet.
* This version allows funnel for a person, not for a tag on the gateway. See below.
* Containers that listen on a port without exposing or publishing it are hidden from the owner page.

### Where I Would Take It Next
Tags. If the gateway carried a tag, funnel could be allowed for the app wherever it runs, instead of for a person. I think that is a neater solution. So why didn't I do it? I realised this after I had got this version working and basically didn't have time to rewrite this. 

I'd also build on the logging so that it can be exported and/or added to the Owner screen where it could be filtered to see who accessed what and when. For guest users it would be nice to add a login and password to collect information on users who access the funnel content. So for demos or events it would be a nice way of keeping track of participants.

---

<a id="get-in-touch"></a>
## 📬 Get in Touch

If you are stuck on setup, or you want to share how you used it, I am happy to help.

### **Technical Help**
If something is not working, please **[Open an Issue](https://github.com/rilhia/docker-container-gate/issues)** so others can benefit from the solution too.

### **Personal & Professional**
[![LinkedIn](https://img.shields.io/badge/LinkedIn-Connect-blue?style=for-the-badge&logo=linkedin)](https://www.linkedin.com/in/rilhia/)

---

<a id="how-the-code-is-organised"></a>
## How the code is organised
*(For developers reading the source. If you just want to use the gateway, you can ignore this.)*

The flow is: Docker and Tailscale → identity → rules → proxy → your app.

All the Go code is in `app/`, in one package.

* **`main.go`**: starts the tsnet node, opens the Funnel listener and wires everything together.
* **`access.go`**: deals with identity, the four options and the owner check.
* **`docker.go`**: finds containers through the Docker socket and keeps the list current.
* **`proxy.go`**: routes requests, checks the rules and runs the reverse proxy.
* **`kick_out.go`**: ends connections when someone's access is removed.
* **`owner.go`**: the owner page and its checks.
* **`rootports.go`**: opens and closes a listener for each gateway port.
* **`store.go`**: saves your choices to a file.
* **`accesslog.go`**: the access log, as JSON lines on stdout.
* **`templates/`**: the home page and the owner page.
* **`gate_test.go`**: the tests.

The access log can be read with `docker logs docker-container-gate 2>/dev/null | jq .`

---

<a id="development"></a>
## 🏗️ Development

With Go installed:

```bash
cd app
go vet ./...
go test -v -race ./...
```

Or with Docker, if you don't have Go running on your machine. The tests don't need Tailscale or the Docker socket:

```bash
docker run --rm -v "$PWD/app":/src -w /src golang:1.27 go test -v -race ./...
```

The first run downloads the Tailscale library, so it takes a little while.

---

<a id="license"></a>
## 📄 License

This project is released under the **MIT License**. You are free to use, modify and distribute it, including for commercial purposes, as long as the copyright notice and licence text are kept. See the [LICENSE](LICENSE) file for the full text.

---

<a id="disclaimer"></a>
### Disclaimer
*This is a basic example for learning and demonstration. It is provided as it is, without any guarantee. It exposes your containers to the people and networks you choose, so check your settings and run it on a machine you control. Always agree adding a device or turning on Funnel with the admin of your Tailscale network.*
