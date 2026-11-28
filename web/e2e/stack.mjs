// Adapted from the MIT BFF template; see ../PROVENANCE.md.
import { spawn } from "node:child_process";
import path from "node:path";

function required(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required; run through Bazel`);
  return value;
}

export function browserLaunchOptions() {
  if (process.platform !== "linux" || process.arch !== "x64") {
    throw new Error("The pinned browser requires Linux x86_64");
  }
  const browser = path.resolve(required("BROWSER_DIR"));
  const env = { ...process.env };
  for (const name of [
    "GH_TOKEN",
    "GITHUB_TOKEN",
    "ACTIONS_RUNTIME_TOKEN",
    "ACTIONS_ID_TOKEN_REQUEST_TOKEN",
  ])
    delete env[name];
  return {
    executablePath: path.join(browser, "chrome-headless-shell"),
    env: {
      ...env,
      LD_LIBRARY_PATH: path.join(browser, "lib"),
      FONTCONFIG_SYSROOT: path.join(browser, "fontconfig-root"),
      HOME: required("TEST_TMPDIR"),
    },
  };
}

function ready(child) {
  return new Promise((resolve, reject) => {
    let output = "";
    const timer = setTimeout(
      () => reject(new Error("BFF fixture readiness timed out")),
      15000,
    );
    child.once("error", (error) => {
      clearTimeout(timer);
      reject(error);
    });
    child.once("exit", () => {
      clearTimeout(timer);
      reject(new Error("BFF fixture exited before readiness"));
    });
    child.stdout.on("data", (chunk) => {
      output += chunk;
      if (!output.includes("\n")) return;
      clearTimeout(timer);
      try {
        resolve(JSON.parse(output.slice(0, output.indexOf("\n"))));
      } catch {
        reject(new Error("BFF fixture returned invalid readiness"));
      }
    });
  });
}

async function stop(child) {
  if (child.exitCode !== null || child.signalCode !== null) return;
  const exited = new Promise((resolve) => child.once("exit", resolve));
  child.kill("SIGTERM");
  await exited;
}

export async function startBoard(scene = process.env.BFF_SCENE || "", listen = "", options = {}) {
  const args = [`--assets=${path.resolve(required("WEB_DIST"))}`];
  if (scene) args.push(`--scene=${scene}`);
  if (listen) args.push(`--listen=${listen}`);
  if (options.stateDir) args.push(`--state-dir=${options.stateDir}`);
  if (options.receiptLog) args.push(`--receipt-log=${options.receiptLog}`);
  if (options.outageCall) args.push(`--outage-call=${options.outageCall}`);
  const child = spawn(path.resolve(required("BFF_BIN")), args, {
    stdio: ["ignore", "pipe", "inherit"],
  });
  try {
    const { origin, token } = await ready(child);
    return { origin, token, close: () => stop(child) };
  } catch (error) {
    await stop(child);
    throw error;
  }
}
