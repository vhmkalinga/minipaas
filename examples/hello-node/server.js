const http = require("http");

const port = Number(process.env.PORT) || 8080;
const started = new Date().toISOString();

const server = http.createServer((req, res) => {
  console.log(`${req.method} ${req.url}`);
  res.writeHead(200, { "Content-Type": "text/plain" });
  res.end(`Hello from minipaas!\nrelease started ${started}\n${process.env.GREETING ?? ""}\n`);
});

server.listen(port, () => console.log(`listening on ${port}`));

// minipaas sends SIGTERM to the old release after switching traffic away.
process.on("SIGTERM", () => {
  console.log("SIGTERM: finishing open requests");
  server.close(() => process.exit(0));
});
