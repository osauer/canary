# Documentation diagram sources

Component symbols in these SVG diagrams come from Tabler Icons 3.45.0 and are
inlined (`ICON-LICENSE.txt`).

Four diagrams also have a PNG, used as the share image of the page that
shows them. Render those again after their SVG changes (`rsvg-convert` comes
with librsvg):

```sh
for f in policy-lifecycle sensor-authority-pipeline storage-overview system-architecture; do
  rsvg-convert --zoom=2 "$f.svg" --output "$f.png"
done
```
