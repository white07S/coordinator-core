// Two open fonts are bundled, so that a theme (server.status_theme) can name them in --sans and --mono.
import "@fontsource-variable/geist";
import "@fontsource-variable/geist-mono";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ThemeProvider } from "next-themes";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";

import { App } from "./App";
import "./index.css";

const queries = new QueryClient();

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    {/* The scheme follows the device; the switch may force it. It is written to <html data-scheme>. */}
    <ThemeProvider attribute="data-scheme" defaultTheme="system" enableSystem disableTransitionOnChange>
      <QueryClientProvider client={queries}>
        <App />
      </QueryClientProvider>
    </ThemeProvider>
  </StrictMode>,
);
