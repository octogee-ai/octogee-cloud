import {getConnector} from "@octogee/core/connectors";
import {readFileSync} from "node:fs";
const {action,id,token,fields,scopes} = JSON.parse(readFileSync(0,"utf8"));
const provider = getConnector(id);
if (!provider) process.exit(1);
let identity, probe;
switch (action) {
  case "revoke":
    await provider.revokeStoredFields(fields);
    break;
  case "fields":
    identity = await provider.validateFields(fields);
    break;
  case "stored":
    identity = await (provider.validateStoredFields ?? provider.validateFields)(fields);
    break;
  case "verify":
  case "identity":
    identity = await provider.fetchIdentity(token);
    if (action === "verify" && provider.deepProbe) probe = await provider.deepProbe(token,scopes);
    break;
  default:
    process.exit(1);
}
process.stdout.write(JSON.stringify({accountLabel:identity?.accountLabel,probe}));
