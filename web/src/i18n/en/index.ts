import shell from "./shell";
import accounts from "./accounts";
import settings from "./settings";
import requests from "./requests";

const dictionaries: Record<string, string>[] = [shell, accounts, settings, requests];

const merged: Record<string, string> = {};
for (const d of dictionaries) Object.assign(merged, d);

export default merged;
