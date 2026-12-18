#!/usr/bin/env node
import { fileURLToPath } from "node:url";
import { runServiceMain } from "@chaitin-ai/octobus-sdk";
import { service } from "../netapi__netapi/src/service.js";
runServiceMain(service, { entryFile: fileURLToPath(new URL("../netapi__netapi/bin/netapi.js", import.meta.url)) });
