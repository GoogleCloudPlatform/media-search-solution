// Copyright 2024 Google, LLC
// 
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// 
//     https://www.apache.org/licenses/LICENSE-2.0
// 
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// Author: rrmcguinness (Ryan McGuinness)


import {Box, Grid2, Typography} from "@mui/material";
import {Segment} from "../shared/model";

// Parses "HH:MM:SS" or "MM:SS" into seconds. Returns undefined for anything
// else so a malformed timestamp never produces NaN in the media fragment URL.
export const timestampToSeconds = (ts: string): number | undefined => {
    const parts = ts.trim().split(':').map((p) => Number(p));
    if (parts.length < 2 || parts.length > 3 || parts.some((n) => !Number.isInteger(n) || n < 0)) {
        return undefined;
    }
    return parts.reduce((total, n) => total * 60 + n, 0);
};

// Model output sometimes contains literal "\n" escape sequences instead of
// real newlines; normalize both so the script renders as separate lines.
export const normalizeScript = (script: string): string =>
    script.replace(/\\n/g, '\n');

const SegmentData = ({url, segment}: { url: string, segment: Segment }) => {
    const start = timestampToSeconds(segment.start);
    const end = timestampToSeconds(segment.end);
    const fragment = start === undefined ? '' : `#t=${start}${end === undefined ? '' : `,${end}`}`;

    return (
        <>
            <Grid2 size={{xs: 12, md: 6}}>
                <Grid2 container spacing={2}>
                    <Grid2 size={4} sx={{fontWeight: 800}}>Sequence</Grid2>
                    <Grid2 size={4} sx={{fontWeight: 800}}>Start</Grid2>
                    <Grid2 size={4} sx={{fontWeight: 800}}>End</Grid2>

                    <Grid2 size={4}>{segment.sequence}</Grid2>
                    <Grid2 size={4}>{segment.start}</Grid2>
                    <Grid2 size={4}>{segment.end}</Grid2>
                </Grid2>
            </Grid2>
            <Grid2 size={{xs: 12, md: 6}} sx={{minWidth: 0}}>
                <Box sx={{display: 'flex', justifyContent: 'center', alignItems: 'center', padding: 2, minWidth: 0}}>
                    {/* width/maxWidth keep the player inside its grid cell; without them the
                        video renders at its intrinsic width and overlaps the segment table. */}
                    <video controls preload="metadata"
                           style={{width: '100%', maxWidth: '100%', height: 'auto', border: '1px solid #4285F4', borderRadius: '10px', boxShadow: '1px 1px 6px 1px #666'}}>
                        <source src={`${url}${fragment}`} type="video/mp4"/>
                    </video>
                </Box>
            </Grid2>
            <Grid2 size={12} sx={{textAlign: 'left'}}>
                {/* Rendered as text (not HTML): the script is model-generated content. */}
                <Typography component="div" variant="body2" sx={{whiteSpace: 'pre-line'}}>
                    {normalizeScript(segment.script)}
                </Typography>
            </Grid2>
        </>)
};

export default SegmentData
