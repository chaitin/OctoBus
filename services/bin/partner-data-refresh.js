#!/usr/bin/env node

import { fileURLToPath } from "node:url";
import { runServiceMain } from "@chaitin-ai/octobus-sdk";

import { service } from "../partner__data-refresh/src/service.js";

runServiceMain(service, {
  entryFile: fileURLToPath(new URL("../partner__data-refresh/bin/partner-data-refresh.js", import.meta.url)),
});
