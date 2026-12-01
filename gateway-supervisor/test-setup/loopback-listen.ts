import net from "node:net";

// macOS lets an explicit host:port bind coexist with — and capture the
// loopback traffic of — another socket's wildcard bind on the same port
// (libuv sets SO_REUSEADDR on every TCP listener). Test servers bind
// ephemeral wildcard ports while their clients dial 127.0.0.1, so any
// process that re-binds a probed port explicitly can answer a test's
// requests with foreign 401s/404s. Rebinding every test listener to
// 127.0.0.1 makes it the most-specific match for the address its clients
// dial.
const WILDCARD_HOSTS = new Set(["0.0.0.0", "::", ""]);
const originalListen = net.Server.prototype.listen;

net.Server.prototype.listen = function listen(this: net.Server, ...args: unknown[]): net.Server {
  if (typeof args[0] === "number" && typeof args[1] === "string") {
    if (WILDCARD_HOSTS.has(args[1])) args[1] = "127.0.0.1";
  } else if (typeof args[0] === "number") {
    args.splice(1, 0, "127.0.0.1");
  } else if (typeof args[0] === "object" && args[0] !== null && "port" in args[0]) {
    const options = args[0] as net.ListenOptions;
    if (options.path === undefined && (options.host === undefined || WILDCARD_HOSTS.has(options.host))) {
      args[0] = { ...options, host: "127.0.0.1" };
    }
  }
  return (originalListen as (...listenArgs: unknown[]) => net.Server).apply(this, args);
};
