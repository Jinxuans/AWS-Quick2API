import shell from "./shell";
import accounts from "./accounts";
import settings from "./settings";
import requests from "./requests";
import prompts from "./prompts";

const dictionaries: Record<string, string>[] = [shell, accounts, settings, requests, prompts];

const merged: Record<string, string> = {};
for (const d of dictionaries) Object.assign(merged, d);

export default merged;
