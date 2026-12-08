import { Component } from 'react';
import type { ReactNode } from 'react';
import { Button, Paper, Stack, Typography } from './ui';
import { Brand } from './components';

export class ErrorBoundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  render() {
    if (!this.state.failed) return this.props.children;
    return (
      <Stack component="main" style={{ minHeight: '100dvh', padding: 24, alignItems: 'center', justifyContent: 'center' }}>
        <Paper variant="outlined" style={{ width: '100%', maxWidth: 500, padding: 32 }}>
          <Brand />
          <Typography component="h1" variant="h3" style={{ marginTop: 32 }}>The dashboard could not be loaded</Typography>
          <Typography color="text.secondary" style={{ marginTop: 12 }}>Reload the page to get the latest dashboard files and reconnect to your server.</Typography>
          <Button variant="contained" onClick={() => window.location.reload()} style={{ marginTop: 24 }}>Reload dashboard</Button>
        </Paper>
      </Stack>
    );
  }
}
