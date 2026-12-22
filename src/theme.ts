import type { ThemeOptions } from "@codeatlasdev/ui/vite";

/**
 * LowBloat identity: light paper, dark ink, zero radius, no shadows or blur,
 * the same in every app. The colors are the app's own, from its logo:
 * LowQuery is the blue tile (#5aa9ff). It is the signal color, and paper, ink,
 * borders and gray text are tinted with its hue (252° in OKLCH) at the
 * lightness every LowBloat app uses, so contrast is the same in all of them.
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
					background: "#ecf3fc",
					sunken: "#dfebf9",
					surface: "#f9fcff",
					overlay: "#f9fcff",
					text: "#131a22",
					textSecondary: "#4a5664",
					textHint: "#5a697a",
					borderSubtle: "#cbd9e9",
					border: "#a2b0c0",
					borderStrong: "#4a5664",
					success: "#247a48",
					error: "#b42318",
				},
				dark: {
					brand: "#5aa9ff",
					background: "#131a22",
					sunken: "#0c141e",
					surface: "#17212d",
					overlay: "#1b2735",
					text: "#f9fcff",
					textSecondary: "#adbfd4",
					textHint: "#a2b0c0",
					borderSubtle: "#2a3542",
					border: "#384657",
					borderStrong: "#a2b0c0",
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
			"--ca-brand-contrast": "#131a22",
			"--ca-brand-text": "#0b5cab",
			"--ca-scrim-blur": "none",
		},
		dark: {
			"--ca-brand-fill": "#5aa9ff",
			"--ca-brand-fill-hover": "#82bfff",
			"--ca-brand-contrast": "#131a22",
			"--ca-brand-text": "#9accff",
			"--ca-scrim-blur": "none",
		},
	},
};
