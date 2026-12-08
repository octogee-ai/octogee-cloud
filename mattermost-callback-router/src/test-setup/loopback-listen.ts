import net from "node:net";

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
