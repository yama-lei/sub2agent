//! `/status`'s part about the server: its address, whether it answers, who
//! the API key belongs to and whether it is valid. Read in the background
//! with a short wait, so the page opens at once.

use std::time::Duration;

use ratatui::text::Line;
use sub_api::ApiError;

use super::{App, Task};
use crate::choices::one_line;
use crate::page::Page;
use crate::reader::{Reader, heading, pair};
use crate::server::{self, Reading};

const STATUS_WAIT: Duration = Duration::from_secs(3);

impl App {
    /// Opens the page with the server still being read, then fills it in
    /// if it is still open.
    pub(super) fn show_status_with_server(&mut self, mut lines: Vec<Line<'static>>) {
        let base = lines.clone();
        lines.extend(heading_lines());
        lines.push(pair("Server", "checking…"));
        let id = self.show_page(|id| Page::reader(id, Reader::fixed("Status", lines)));
        self.spawn(async move {
            let read = server::read(STATUS_WAIT).await;
            Task::Then(Box::new(move |app, _| {
                if app.page.as_ref().map(|page| page.id) != Some(id) {
                    return;
                }
                let mut lines = base;
                lines.extend(heading_lines());
                lines.extend(server_lines(&read));
                app.page = Some(Page::reader(id, Reader::fixed("Status", lines)));
            }))
        });
    }
}

fn heading_lines() -> Vec<Line<'static>> {
    vec![Line::raw(""), heading("Server")]
}

/// Never the account behind an agent or the user's email.
fn server_lines(read: &Result<Reading, String>) -> Vec<Line<'static>> {
    let reading = match read {
        Ok(reading) => reading,
        Err(why) => return vec![pair("Server", format!("unreadable: {}", one_line(why)))],
    };
    let address = || pair("Server", one_line(&reading.address));
    match &reading.me {
        Ok(me) => vec![
            address(),
            pair("Reachable", "yes"),
            pair("User", one_line(&me.user)),
            pair("API key", "valid"),
        ],
        Err(ApiError::NoServer) => vec![pair("Server", "not set (sub login)")],
        Err(ApiError::Address(why)) => {
            vec![pair("Server", format!("not valid: {}", one_line(why)))]
        }
        Err(ApiError::Clear(_)) => {
            vec![address(), pair("Reachable", "not checked · HTTPS required")]
        }
        Err(ApiError::NoKey) => vec![address(), pair("API key", "not set (sub login)")],
        Err(ApiError::Connect(why)) => vec![
            address(),
            pair("Reachable", format!("no: {}", one_line(why))),
        ],
        Err(ApiError::KeyRefused) => vec![
            address(),
            pair("Reachable", "yes"),
            pair("API key", "refused (sub login)"),
        ],
        Err(error) => vec![
            address(),
            pair("Reachable", "yes"),
            pair(
                "API key",
                format!("unknown: {}", one_line(&error.to_string())),
            ),
        ],
    }
}
