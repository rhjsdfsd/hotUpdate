const net = require("net");

const listenHost = "0.0.0.0";
const listenPort = 18084;
const targetHost = "127.0.0.1";
const targetPort = 18083;

const server = net.createServer((client) => {
  const target = net.connect(targetPort, targetHost);

  client.setTimeout(10 * 60 * 1000);
  target.setTimeout(10 * 60 * 1000);
  client.pipe(target);
  target.pipe(client);

  const close = () => {
    client.destroy();
    target.destroy();
  };
  client.on("error", close);
  target.on("error", close);
  client.on("timeout", close);
  target.on("timeout", close);
});

server.on("error", (error) => {
  process.stderr.write(`[LAN proxy] ${error.message}\n`);
  process.exit(1);
});

server.listen(listenPort, listenHost, () => {
  process.stdout.write(`[LAN proxy] ${listenHost}:${listenPort} -> ${targetHost}:${targetPort}\n`);
});
