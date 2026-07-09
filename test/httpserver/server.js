"use strict";

const http = require("http");
const fs = require("fs");
const path = require("path");

const host = process.env.HOST || "0.0.0.0";
const port = Number(process.env.PORT) || 8080;

const indexPath = path.join(__dirname, "index.html");

const server = http.createServer((req, res) => {
  // Answer the browser's automatic favicon probe cheaply so it does not cost a
  // second slow round trip over the radio link.
  if (req.url === "/favicon.ico") {
    res.writeHead(204, { Connection: "close" });
    res.end();
    return;
  }

  // Re-read the HTML on every request so edits show up without restarting.
  let indexHtml;
  try {
    indexHtml = fs.readFileSync(indexPath);
  } catch (err) {
    res.writeHead(500, {
      "Content-Type": "text/plain; charset=utf-8",
      Connection: "close",
    });
    res.end("Failed to read index.html: " + err.message);
    return;
  }

  res.writeHead(200, {
    "Content-Type": "text/html; charset=utf-8",
    "Cache-Control": "no-store",
    Connection: "close",
  });
  res.end(indexHtml);
});

server.listen(port, host, () => {
  console.log(`HTTP server listening on http://${host}:${port}`);
});
