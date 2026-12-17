import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { AppProvider } from "./store";
import { App } from "./App";
import "./styles/tokens.css";
import "./styles/base.css";
import "./styles/components.css";
import "./styles/shell.css";
import "./styles/pages.css";
import "./styles/keys.css";
import "./styles/onboarding.css";
import "./styles/accounts.css";
import "./styles/lang.css";

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <AppProvider>
      <App />
    </AppProvider>
  </StrictMode>,
);
