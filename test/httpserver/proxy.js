"use strict";

// Local reverse proxy for browsing a slow VARA-IP link with Chrome.
//
// Run this on the machine where Chrome is. Chrome connects to
// http://localhost:8080 (instant, local), while this proxy patiently talks to
// the remote HTTP server over the radio link with NO timeouts of its own. This
// decouples Chrome's built-in connection timeout from the multi-second RTT of
// the VARA link, so the browser never gives up on the page.
//
//   TARGET=http://10.44.0.2:8080 PORT=8080 node proxy.js
//
// Defaults: listen on 127.0.0.1:8080, forward to http://10.44.0.2:8080.

const http = require("http");
const { URL } = require("url");

const listenHost = process.env.LISTEN_HOST || "127.0.0.1";
const listenPort = Number(process.env.PORT) || 8080;
const target = new URL(process.env.TARGET || "http://10.44.0.2:8080");

const server = http.createServer((clientReq, clientRes) => {
  // Never time out the browser-facing socket.
  clientReq.socket.setTimeout(0);
  clientReq.socket.setNoDelay(true);

  const upstream = http.request(
    {
      host: target.hostname,
      port: target.port || 80,
      method: clientReq.method,
      path: clientReq.url,
      headers: { ...clientReq.headers, host: target.host },
      // No socket timeout: wait as long as the radio link needs.
      timeout: 0,
    },
    (upstreamRes) => {
      clientRes.writeHead(upstreamRes.statusCode, upstreamRes.headers);
      upstreamRes.pipe(clientRes);
    }
  );

  upstream.on("socket", (s) => {
    s.setTimeout(0);
    s.setNoDelay(true);
  });

  upstream.on("error", (err) => {
    console.error("upstream error:", err.message);
    if (!clientRes.headersSent) {
      clientRes.writeHead(502, { "Content-Type": "text/plain" });
    }
    clientRes.end("proxy upstream error: " + err.message + "\n");
  });

  clientReq.pipe(upstream);
});

// Disable Node's own request timeout (default 0 already, set explicitly).
server.requestTimeout = 0;
server.headersTimeout = 0;
server.timeout = 0;
server.keepAliveTimeout = 0;

server.listen(listenPort, listenHost, () => {
  console.log(
    `proxy: http://${listenHost}:${listenPort}  ->  ${target.href}  (no timeouts)`
  );
});
