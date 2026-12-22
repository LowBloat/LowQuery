import type { ThemeOptions } from "@codeatlasdev/ui/vite";

/**
 * LowBloat identity: light paper, dark ink, zero radius, no shadows or blur,
 * the same in every app. The signal color is the app's own, taken from its
 * logo: LowQuery is the blue tile (#5aa9ff) with paper (#f1f3ee) and ink
 * (#171a17). Text uses darker or lighter blues, for contrast.
 */
export const theme: ThemeOptions = {
	presets: [
		{
			id: "lowbloat",
			color: "#5aa9ff",
			label: "LowBloat",
			colors: {
				light: {
					brand: "#0b5cab",
					background: "#f1f3ee",
					sunken: "#e8ebe3",
					surface: "#fbfcf8",
					overlay: "#fbfcf8",
					text: "#171a17",
					textSecondary: "#4f584f",
					textHint: "#606b60",
					borderSubtle: "#d4d9d0",
					border: "#a9b1a5",
					borderStrong: "#4f584f",
					success: "#247a48",
					error: "#b42318",
				},
				dark: {
					brand: "#5aa9ff",
					background: "#171a17",
					sunken: "#111510",
					surface: "#1d221c",
					overlay: "#222821",
					text: "#fbfcf8",
					textSecondary: "#b8c0b0",
					textHint: "#a9b1a5",
					borderSubtle: "#2f362d",
					border: "#41473e",
					borderStrong: "#a9b1a5",
					success: "#7ac394",
					error: "#f28f84",
				},
			},
		},
	],
	defaultPreset: "lowbloat",
	defaultScheme: "system",
	defaultStyle: "flat",
	fonts: {
		body: '"Inter Variable", Inter, "Segoe UI", system-ui, sans-serif',
		mono: '"Cascadia Mono", "Cascadia Code", Consolas, "SF Mono", monospace',
	},
	radius: 0,
	density: "compact",
	elevation: "none",
	motion: { enter: "none" },
	overrides: {
		light: {
			"--ca-brand-fill": "#5aa9ff",
			"--ca-brand-fill-hover": "#3f97f7",
			"--ca-brand-contrast": "#171a17",
			"--ca-brand-text": "#0b5cab",
			"--ca-scrim-blur": "none",
		},
		dark: {
			"--ca-brand-fill": "#5aa9ff",
			"--ca-brand-fill-hover": "#82bfff",
			"--ca-brand-contrast": "#171a17",
			"--ca-brand-text": "#9accff",
			"--ca-scrim-blur": "none",
		},
	},
};
