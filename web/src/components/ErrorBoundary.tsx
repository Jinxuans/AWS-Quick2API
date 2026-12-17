import { Component, type ErrorInfo, type ReactNode } from "react";
import { Button } from "./ui";
import { t } from "../i18n";

interface Props {
  children: ReactNode;
  /** Names the region in the fallback, e.g. the card title. */
  title?: string;
}

interface State {
  error: Error | null;
}

/**
 * Keeps one card's render failure from unmounting the console. The error is
 * still logged; this section shows an inline retry card instead of a white
 * page.
 */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null };

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("section failed to render", this.props.title ?? "", error, info.componentStack);
  }

  render() {
    if (!this.state.error) return this.props.children;
    return (
      <section className="card" role="alert">
        <div className="card-body stack">
          <p><strong>{t("该区块加载失败")}</strong>{this.props.title ? ` · ${this.props.title}` : ""}</p>
          <p className="cell-sub mono">{this.state.error.message || String(this.state.error)}</p>
          <div className="row-end">
            <Button onClick={() => window.location.reload()}>{t("重新加载")}</Button>
          </div>
        </div>
      </section>
    );
  }
}
