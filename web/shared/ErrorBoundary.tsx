import { Component, type ReactNode } from 'react';

export interface ErrorBoundaryProps {
  children: ReactNode;
  message?: string;
  reloadLabel?: string;
  fallback?: (reload: () => void) => ReactNode;
}

interface ErrorBoundaryState {
  failed: boolean;
}

/**
 * Shared React error boundary for top-level Goby web shells.
 */
export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  override state: ErrorBoundaryState = { failed: false };

  static getDerivedStateFromError(): ErrorBoundaryState {
    return { failed: true };
  }

  private readonly handleReload = () => {
    window.location.reload();
  };

  override render() {
    if (this.state.failed) {
      if (this.props.fallback) {
        return this.props.fallback(this.handleReload);
      }
      return (
        <div role="alert" style={{ padding: '2rem', textAlign: 'center' }}>
          <p>{this.props.message ?? 'Something went wrong while rendering the application.'}</p>
          <button type="button" onClick={this.handleReload}>
            {this.props.reloadLabel ?? 'Reload'}
          </button>
        </div>
      );
    }
    return this.props.children;
  }
}
