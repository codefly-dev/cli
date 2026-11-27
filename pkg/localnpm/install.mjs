// Install and build each owner's source in dependency order. A library's
// devDependencies belong to its own build. Combining them with the consuming
// page can introduce incompatible compiler versions, React types or peer aliases.
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const project = process.cwd();
const selected = JSON.parse(
	fs.readFileSync(".codefly-local-npm/packages.json", "utf8"),
);
const byName = new Map(selected.map((pkg) => [pkg.name, pkg]));
const read = (dir) =>
	JSON.parse(fs.readFileSync(path.join(dir, "package.json"), "utf8"));
const save = (dir, doc) =>
	fs.writeFileSync(
		path.join(dir, "package.json"),
		JSON.stringify(doc, null, 2) + "\n",
	);
const run = (cwd, command, args) =>
	execFileSync(command, args, { cwd, stdio: "inherit" });
const scopes = new Set(
	JSON.parse(fs.readFileSync(".codefly-local-npm/scopes.json", "utf8")),
);
const owned = (name) =>
	byName.has(name) ||
	name === "codefly" ||
	(name.startsWith("@") && scopes.has(name.split("/")[0]));
const scratch = fs.mkdtempSync(
	path.join(os.tmpdir(), "codefly-package-build-"),
);
const packed = new Map();
const fields = [
	"dependencies",
	"optionalDependencies",
	"peerDependencies",
	"devDependencies",
];

function install(dir, pkgs) {
	run(dir, "npm", [
		"install",
		"--package-lock-only",
		"--ignore-scripts",
		"--no-audit",
		"--no-fund",
	]);
	const lock = JSON.parse(
		fs.readFileSync(path.join(dir, "package-lock.json"), "utf8"),
	).packages;
	for (const [key, entry] of Object.entries(lock)) {
		const match = /(?:^|\/)node_modules\/((?:@[^/]+\/)?[^/]+)$/.exec(key);
		if (
			match &&
			(owned(match[1]) || (entry.name && owned(entry.name))) &&
			(!pkgs.has(match[1]) ||
				!entry.link ||
				entry.resolved !== pkgs.get(match[1]))
		)
			throw new Error("npm resolved outside local source: " + key);
	}
	for (const [name, loc] of pkgs) {
		if (lock["node_modules/" + name]?.resolved !== loc)
			throw new Error("missing local workspace link for " + name);
	}
	run(dir, "npm", ["ci", "--ignore-scripts", "--no-audit", "--no-fund"]);
	for (const [name, loc] of pkgs) {
		if (
			fs.realpathSync(path.join(dir, "node_modules", name)) !==
			fs.realpathSync(path.join(dir, loc))
		)
			throw new Error("wrong installed source for " + name);
	}
}

function stageDependencies(dir, doc, pkgs) {
	for (const field of fields) {
		for (const name of Object.keys(doc[field] ?? {})) {
			if (!owned(name) || pkgs.has(name)) continue;
			const artifact = packed.get(name);
			if (!artifact) throw new Error("dependency has no local build: " + name);
			const loc = path.join(".codefly-inputs", path.basename(artifact));
			pkgs.set(name, loc);
			fs.cpSync(artifact, path.join(dir, loc), { recursive: true });
			stageDependencies(dir, read(artifact), pkgs);
		}
	}
}

function build(pkg, index) {
	const target = path.resolve(project, pkg.dir);
	const owner = fs.mkdtempSync(path.join(scratch, "src-"));
	const build = path.join(owner, pkg.source);
	if (pkg.configs)
		fs.cpSync(path.join(project, pkg.configs), owner, { recursive: true });
	const archive = path.join(scratch, "archive-" + index);
	const result = path.join(scratch, "package-" + index);
	fs.mkdirSync(archive);
	fs.mkdirSync(result);
	try {
		fs.cpSync(target, build, { recursive: true });
		const doc = read(build);
		const deps = new Map();
		stageDependencies(build, doc, deps);
		if (fs.existsSync(path.join(build, "pnpm-lock.yaml"))) {
			if (deps.size)
				throw new Error(
					"isolated pnpm lock requires local dependency rewriting for " +
						pkg.name,
				);
			// Use the owner's lock, including its independent peer settings.
			let command = process.platform === "win32" ? "pnpm.cmd" : "pnpm";
			let prefix = [];
			try {
				run(build, command, [
					"install",
					"--ignore-scripts",
					"--frozen-lockfile",
				]);
			} catch (e) {
				if (e.code !== "ENOENT") throw e;
				command = "corepack";
				prefix = ["pnpm"];
				run(build, command, [
					...prefix,
					"install",
					"--ignore-scripts",
					"--frozen-lockfile",
				]);
			}
			const list = execFileSync(
				command,
				[...prefix, "list", "--parseable", "--depth", "Infinity"],
				{ cwd: build, encoding: "utf8", maxBuffer: 32 << 20 },
			);
			for (const dir of list.trim().split("\n")) {
				// pnpm also lists skipped optional packages for other platforms.
				if (!dir || !fs.existsSync(dir) || fs.realpathSync(dir) === fs.realpathSync(build)) continue;
				const { name } = read(dir);
				if (owned(name))
					throw new Error(
						"pnpm resolved outside local source: " +
							name +
							" building " +
							pkg.name,
					);
			}
		} else if (doc.scripts?.build) {
			doc.workspaces = [...deps.values()];
			save(build, doc);
			install(build, deps);
		}
		if (doc.scripts?.build) run(build, "npm", ["run", "build"]);
		// Restore the selected source metadata before packing; only the build
		// directory's temporary workspace graph refers to .codefly-inputs.
		fs.rmSync(path.join(build, ".codefly-inputs"), {
			recursive: true,
			force: true,
		});
		save(build, read(target));
		const listing = execFileSync(
			"npm",
			["pack", "--ignore-scripts", "--json", "--pack-destination", archive],
			{ cwd: build, encoding: "utf8" },
		);
		const [{ filename }] = JSON.parse(listing);
		run(result, "tar", [
			"-xzf",
			path.join(archive, filename),
			"--strip-components=1",
		]);
		const built = read(result);
		delete built.devDependencies;
		delete built.workspaces;
		delete built.scripts;
		save(result, built);
		fs.cpSync(result, target, { recursive: true });
		packed.set(pkg.name, result);
	} finally {
		fs.rmSync(owner, { recursive: true, force: true });
		fs.rmSync(archive, { recursive: true, force: true });
	}
}
try {
	selected.forEach(build);
	install(project, new Map(selected.map((pkg) => [pkg.name, pkg.dir])));
} finally {
	fs.rmSync(scratch, { recursive: true, force: true });
}
